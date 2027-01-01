package agentcli

// Local deterministic gates (docs/ARCHITECTURE.md §5.2, §6.1.2 #3/#5):
//   - ValidatePlanSubmissionLocal: Gate 1 submit-plan mechanical precheck;
//   - RunLocalVerifyGate: executor submit-verify [--repair] local hard gate
//     (approved_scope / sensitive blacklist / >5MiB / conflict markers /
//     credentials -> run the approved verify commands -> canonical commit ->
//     optional push with v3 credential headers);
//   - RunArchitectFinishLocal: minimal safety close-out for architect-owned
//     tasks (no approved_scope self-binding, still checks sensitive paths,
//     >5MiB blobs, conflict markers and high-confidence credentials).
// Every check only reads the local worktree: .git/config, the tracked
// .gitignore and the real origin remote are never touched.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/744855705/maesgate/core/internal/mgit"
	"github.com/744855705/maesgate/core/internal/procutil"
)

const (
	// v3GateLogTailBytes bounds the command output tail returned on rejection.
	v3GateLogTailBytes = 8 * 1024
	// v3GateTailMarker prefixes a truncated command log tail.
	v3GateTailMarker = "...[truncated]\n"
	// v3GateMaxSubjectRunes bounds a generated commit subject line.
	v3GateMaxSubjectRunes = 100

	// Default X-Maesgate-V3-Mode values used when options leave V3Mode empty.
	v3GateModeTask      = "task"
	v3GateModeRepair    = "repair"
	v3GateModeArchitect = "architect"
)

var (
	// ErrV3PlanRejected reports a submit-plan submission rejected by the local
	// Gate 1 mechanical precheck.
	ErrV3PlanRejected = errors.New("agentcli: plan rejected by local precheck")
	// ErrV3GateRejected reports a local verify / close-out gate rejection.
	ErrV3GateRejected = errors.New("agentcli: local gate rejected submission")
	// ErrV3GateScopeExceeded reports changed files outside approved_scope, or a
	// --repair change touching a test file or test/build config.
	ErrV3GateScopeExceeded = errors.New("agentcli: changed files exceed approved scope")
)

// VerifyGateOptions configures RunLocalVerifyGate.
type VerifyGateOptions struct {
	// RepoDir is the task or repair worktree root.
	RepoDir string
	// BaseSHA is the approved base commit; real changes are computed against it.
	BaseSHA string
	// ApprovedScope is the Gate 1 approved file whitelist. Any change outside it
	// (including an empty scope) is rejected locally.
	ApprovedScope []string
	// Commands are the Gate 1 approved verify commands (normal mode).
	Commands []string
	// StageVerifyCommands are the stage_verify_commands (RepairMode only).
	StageVerifyCommands []string
	// RepairMode enables the --repair rules: test files and test/build config
	// are hard-rejected and StageVerifyCommands are executed.
	RepairMode bool
	// GroupID / TaskID / StageID / Attempt / ApprovalID feed the canonical
	// commit message trailers and the default push target.
	GroupID    string
	TaskID     string
	StageID    string
	Attempt    int
	ApprovalID string
	// Optional Managed Git push after the commit (disabled when HubGitURL is empty).
	HubGitURL    string
	Token        string
	RemoteRef    string
	CredentialID string
	SessionID    string
	LeaseEpoch   int64
	V3Mode       string
}

// VerifyGateResult reports what RunLocalVerifyGate checked, committed and
// pushed. It is filled even when the gate rejects the submission.
type VerifyGateResult struct {
	CommitSHA           string   `json:"commit_sha,omitempty"`
	ChangedFiles        []string `json:"changed_files,omitempty"`
	ScopeExceeded       bool     `json:"scope_exceeded,omitempty"`
	OutOfScopeFiles     []string `json:"out_of_scope_files,omitempty"`
	SensitiveFiles      []string `json:"sensitive_files,omitempty"`
	LargeFiles          []string `json:"large_files,omitempty"`
	CredentialFiles     []string `json:"credential_files,omitempty"`
	ConflictMarkerFiles []string `json:"conflict_marker_files,omitempty"`
	SymlinkEscapeFiles  []string `json:"symlink_escape_files,omitempty"`
	FailedCommand       string   `json:"failed_command,omitempty"`
	CommandLogTail      string   `json:"command_log_tail,omitempty"`
	PushedRef           string   `json:"pushed_ref,omitempty"`
}

// ArchitectFinishOptions configures RunArchitectFinishLocal.
type ArchitectFinishOptions struct {
	// RepoDir is the architect task worktree root.
	RepoDir string
	// BaseSHA is the group base commit; empty falls back to HEAD so only the
	// uncommitted/untracked architect work is inspected.
	BaseSHA string
	// Summary is the short architect summary embedded in the commit subject.
	Summary    string
	GroupID    string
	TaskID     string
	ApprovalID string
	// Optional Managed Git push after the commit (disabled when HubGitURL is empty).
	HubGitURL    string
	Token        string
	RemoteRef    string
	CredentialID string
	SessionID    string
	LeaseEpoch   int64
	V3Mode       string
}

// ArchitectFinishResult reports the safety findings, the canonical commit and
// the pushed ref of an architect close-out.
type ArchitectFinishResult struct {
	CommitSHA           string   `json:"commit_sha,omitempty"`
	ChangedFiles        []string `json:"changed_files,omitempty"`
	SensitiveFiles      []string `json:"sensitive_files,omitempty"`
	LargeFiles          []string `json:"large_files,omitempty"`
	CredentialFiles     []string `json:"credential_files,omitempty"`
	ConflictMarkerFiles []string `json:"conflict_marker_files,omitempty"`
	SymlinkEscapeFiles  []string `json:"symlink_escape_files,omitempty"`
	PushedRef           string   `json:"pushed_ref,omitempty"`
}

// ValidatePlanSubmissionLocal runs the Gate 1 mechanical precheck for a
// submit-plan payload: every proposed file must be a clean repository-relative
// path, must not traverse upwards or escape the repository root through a
// symlink and must not hit the sensitive blacklist; non-docs_only plans need
// non-empty verify commands while docs_only plans accept documentation files
// only (same rule as dag.IsV3StageDocFile).
func ValidatePlanSubmissionLocal(repoDir string, files []string, commands []string, docsOnly bool) error {
	repoAbs, err := v3GateRepoRoot(repoDir)
	if err != nil {
		return err
	}
	for _, raw := range files {
		norm, err := v3GatePlanPath(raw)
		if err != nil {
			return err
		}
		if mgit.IsForbiddenSensitivePath(norm) {
			return fmt.Errorf("%w: %q is a forbidden sensitive path", ErrV3PlanRejected, norm)
		}
		if docsOnly && !v3GateDocFile(norm) {
			return fmt.Errorf("%w: docs_only plan may only propose documentation files, got %q", ErrV3PlanRejected, norm)
		}
		if err := v3GateEnsureInsideRepo(repoAbs, norm); err != nil {
			return err
		}
	}
	if !docsOnly && len(v3GateNonBlank(commands)) == 0 {
		return fmt.Errorf("%w: non-docs_only plan requires at least one verify command", ErrV3PlanRejected)
	}
	return nil
}

// RunLocalVerifyGate executes the executor submit-verify local hard gate:
// approved_scope (+ --repair test-file ban) check, safety scan, sequential
// execution of the approved verify commands, canonical commit and optional
// push to task/<tid> or repair/<sid>/<attempt>.
func RunLocalVerifyGate(ctx context.Context, opts VerifyGateOptions) (VerifyGateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result VerifyGateResult
	repoAbs, err := v3GateRepoRoot(opts.RepoDir)
	if err != nil {
		return result, err
	}
	base := strings.TrimSpace(opts.BaseSHA)
	if base == "" {
		return result, fmt.Errorf("agentcli: verify gate requires BaseSHA in %q", repoAbs)
	}
	changed, err := v3GateChangedFiles(ctx, repoAbs, base)
	if err != nil {
		return result, err
	}
	result.ChangedFiles = changed

	// a. approved_scope hard check (+ --repair test/test-config ban).
	if outOfScope := v3GateScopeViolations(changed, opts.ApprovedScope, opts.RepairMode); len(outOfScope) > 0 {
		result.ScopeExceeded = true
		result.OutOfScopeFiles = outOfScope
		reason := "outside approved_scope"
		if opts.RepairMode {
			reason = "outside approved_scope or a test/test-config file in --repair mode"
		}
		return result, fmt.Errorf("%w: %w: %s: %s", ErrV3GateRejected, ErrV3GateScopeExceeded, reason, strings.Join(outOfScope, ", "))
	}

	// b. sensitive blacklist, symlink escapes, >5MiB blobs, conflict markers and
	// high-confidence credentials.
	findings, err := v3GateScanChanges(repoAbs, changed)
	if err != nil {
		return result, err
	}
	result.SensitiveFiles = findings.sensitive
	result.SymlinkEscapeFiles = findings.symlinkEscapes
	result.LargeFiles = findings.large
	result.ConflictMarkerFiles = findings.conflictMarkers
	result.CredentialFiles = findings.credentials
	if err := findings.rejectionError(); err != nil {
		return result, err
	}

	// c. run the approved verify commands in order and reject on the first
	// non-zero exit code with a bounded log tail.
	commands := opts.Commands
	if opts.RepairMode {
		commands = opts.StageVerifyCommands
	}
	commands = v3GateNonBlank(commands)
	if len(commands) == 0 {
		return result, fmt.Errorf("%w: no approved verify commands configured for %q", ErrV3GateRejected, repoAbs)
	}
	failed, tail, err := v3GateRunCommands(ctx, repoAbs, commands)
	if err != nil {
		result.FailedCommand = failed
		result.CommandLogTail = tail
		return result, err
	}

	// d. canonical commit (only when there is something to commit) and optional push.
	message := v3GateCommitMessage(v3GateVerifySubject(opts), opts.GroupID, opts.TaskID, opts.ApprovalID)
	sha, err := v3GateCommit(ctx, repoAbs, message)
	if err != nil {
		return result, err
	}
	result.CommitSHA = sha
	if strings.TrimSpace(opts.HubGitURL) != "" {
		remoteRef := strings.TrimSpace(opts.RemoteRef)
		if remoteRef == "" {
			if opts.RepairMode {
				if strings.TrimSpace(opts.GroupID) == "" || strings.TrimSpace(opts.StageID) == "" || opts.Attempt <= 0 {
					return result, fmt.Errorf("agentcli: repair push requires GroupID, StageID and Attempt")
				}
				remoteRef = mgit.RepairBranchRef(opts.GroupID, opts.StageID, opts.Attempt)
			} else {
				if strings.TrimSpace(opts.GroupID) == "" || strings.TrimSpace(opts.TaskID) == "" {
					return result, fmt.Errorf("agentcli: task push requires GroupID and TaskID")
				}
				remoteRef = mgit.TaskBranchRef(opts.GroupID, opts.TaskID)
			}
		}
		mode := strings.TrimSpace(opts.V3Mode)
		if mode == "" {
			if opts.RepairMode {
				mode = v3GateModeRepair
			} else {
				mode = v3GateModeTask
			}
		}
		pushed, pushErr := v3GatePush(ctx, repoAbs, opts.HubGitURL, opts.Token, remoteRef, PushHeaders{
			GroupID:      opts.GroupID,
			TaskID:       opts.TaskID,
			CredentialID: opts.CredentialID,
			SessionID:    opts.SessionID,
			LeaseEpoch:   opts.LeaseEpoch,
			V3Mode:       mode,
		})
		if pushErr != nil {
			return result, pushErr
		}
		result.PushedRef = pushed
	}
	return result, nil
}

// RunArchitectFinishLocal performs the minimal safety close-out of an
// architect-owned task: sensitive blacklist, >5MiB blobs, conflict markers and
// high-confidence credentials are hard-checked (no approved_scope self-binding),
// then a canonical commit is created and optionally pushed to task/<tid>.
func RunArchitectFinishLocal(ctx context.Context, opts ArchitectFinishOptions) (ArchitectFinishResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var result ArchitectFinishResult
	repoAbs, err := v3GateRepoRoot(opts.RepoDir)
	if err != nil {
		return result, err
	}
	base := strings.TrimSpace(opts.BaseSHA)
	if base == "" {
		base = "HEAD"
	}
	changed, err := v3GateChangedFiles(ctx, repoAbs, base)
	if err != nil {
		return result, err
	}
	result.ChangedFiles = changed
	findings, err := v3GateScanChanges(repoAbs, changed)
	if err != nil {
		return result, err
	}
	result.SensitiveFiles = findings.sensitive
	result.SymlinkEscapeFiles = findings.symlinkEscapes
	result.LargeFiles = findings.large
	result.ConflictMarkerFiles = findings.conflictMarkers
	result.CredentialFiles = findings.credentials
	if err := findings.rejectionError(); err != nil {
		return result, err
	}
	message := v3GateCommitMessage(v3GateArchitectSubject(opts), opts.GroupID, opts.TaskID, opts.ApprovalID)
	sha, err := v3GateCommit(ctx, repoAbs, message)
	if err != nil {
		return result, err
	}
	result.CommitSHA = sha
	if strings.TrimSpace(opts.HubGitURL) != "" {
		remoteRef := strings.TrimSpace(opts.RemoteRef)
		if remoteRef == "" {
			if strings.TrimSpace(opts.GroupID) == "" || strings.TrimSpace(opts.TaskID) == "" {
				return result, fmt.Errorf("agentcli: architect push requires GroupID and TaskID")
			}
			remoteRef = mgit.TaskBranchRef(opts.GroupID, opts.TaskID)
		}
		mode := strings.TrimSpace(opts.V3Mode)
		if mode == "" {
			mode = v3GateModeArchitect
		}
		pushed, pushErr := v3GatePush(ctx, repoAbs, opts.HubGitURL, opts.Token, remoteRef, PushHeaders{
			GroupID:      opts.GroupID,
			TaskID:       opts.TaskID,
			CredentialID: opts.CredentialID,
			SessionID:    opts.SessionID,
			LeaseEpoch:   opts.LeaseEpoch,
			V3Mode:       mode,
		})
		if pushErr != nil {
			return result, pushErr
		}
		result.PushedRef = pushed
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// internal helpers
// ---------------------------------------------------------------------------

// v3GateRepoRoot validates that repoDir exists and is inside a git work tree.
func v3GateRepoRoot(repoDir string) (string, error) {
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	if !isGitWorkTree(context.Background(), abs) {
		return "", fmt.Errorf("%w: %q", ErrNotGitRepository, abs)
	}
	return abs, nil
}

// v3GateNormalizeRepoPath mirrors mgit.normalizeRepoPath so local scope checks
// agree with the server-side pre-receive matrix.
func v3GateNormalizeRepoPath(raw string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
	for strings.HasPrefix(norm, "./") {
		norm = strings.TrimPrefix(norm, "./")
	}
	return strings.TrimPrefix(norm, "/")
}

// v3GatePlanPath validates one proposed file path and returns its cleaned
// repository-relative form.
func v3GatePlanPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: proposed file path is empty", ErrV3PlanRejected)
	}
	if strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%w: proposed file path contains NUL", ErrV3PlanRejected)
	}
	norm := strings.ReplaceAll(trimmed, "\\", "/")
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(norm, "~") || (len(norm) >= 2 && norm[1] == ':') {
		return "", fmt.Errorf("%w: proposed file path %q must be repository-relative", ErrV3PlanRejected, trimmed)
	}
	if strings.HasSuffix(norm, "/") {
		return "", fmt.Errorf("%w: proposed file path %q must name a file, not a directory", ErrV3PlanRejected, trimmed)
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: proposed file path %q must not traverse upwards", ErrV3PlanRejected, trimmed)
		}
	}
	cleaned := path.Clean(norm)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: proposed file path %q is not a file inside the repository", ErrV3PlanRejected, trimmed)
	}
	return cleaned, nil
}

// v3GateEnsureInsideRepo resolves the deepest existing ancestor of rel with
// filepath.EvalSymlinks and rejects paths that escape the repository root.
func v3GateEnsureInsideRepo(repoAbs, rel string) error {
	rootReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		return fmt.Errorf("agentcli: resolve repository root %q: %v", repoAbs, err)
	}
	probe := filepath.Join(rootReal, filepath.FromSlash(rel))
	for {
		if _, statErr := os.Lstat(probe); statErr == nil {
			break
		} else if !os.IsNotExist(statErr) {
			return fmt.Errorf("agentcli: stat %q: %v", probe, statErr)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	resolved, err := filepath.EvalSymlinks(probe)
	if err != nil {
		return fmt.Errorf("agentcli: resolve %q: %v", probe, err)
	}
	if !v3GatePathInside(rootReal, resolved) {
		return fmt.Errorf("%w: %q resolves outside the repository root (%q)", ErrV3PlanRejected, rel, resolved)
	}
	return nil
}

func v3GatePathInside(root, target string) bool {
	if samePath(root, target) {
		return true
	}
	return strings.HasPrefix(target, root+string(os.PathSeparator))
}

// v3GateDocFile mirrors dag.IsV3StageDocFile so docs_only plans are checked with
// the same documentation rule on both ends.
func v3GateDocFile(p string) bool {
	norm := v3GateNormalizeRepoPath(p)
	if norm == "" {
		return false
	}
	if strings.HasPrefix(norm, "docs/") || strings.HasPrefix(norm, "doc/") {
		return true
	}
	base := strings.ToLower(path.Base(norm))
	switch path.Ext(base) {
	case ".md", ".markdown", ".mdx", ".txt", ".rst", ".adoc":
		return true
	}
	switch base {
	case "readme", "license", "licence", "changelog", "contributing", "code_of_conduct":
		return true
	}
	return false
}

func v3GateNonBlank(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// v3GateChangedFiles lists the real changes relative to baseSHA: tracked and
// staged changes plus untracked (non-ignored) files. Rename detection is
// disabled so both the old and the new path must stay inside the scope.
func v3GateChangedFiles(ctx context.Context, repoAbs, baseSHA string) ([]string, error) {
	rev := runGit(ctx, repoAbs, "rev-parse", "--verify", "--quiet", baseSHA+"^{commit}")
	if !rev.ok() || rev.out() == "" {
		return nil, fmt.Errorf("%w: %q (%s)", ErrBaseCommitNotFound, baseSHA, rev.detail())
	}
	diff := runGit(ctx, repoAbs, "diff", "--name-only", "--no-renames", "-z", rev.out())
	if !diff.ok() {
		return nil, diff.failure("diff", repoAbs)
	}
	untracked := runGit(ctx, repoAbs, "ls-files", "--others", "--exclude-standard", "-z")
	if !untracked.ok() {
		return nil, untracked.failure("ls-files", repoAbs)
	}
	seen := map[string]bool{}
	files := make([]string, 0, 8)
	add := func(raw string) {
		for _, item := range strings.Split(raw, "\x00") {
			norm := v3GateNormalizeRepoPath(item)
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			files = append(files, norm)
		}
	}
	add(diff.stdout)
	add(untracked.stdout)
	sort.Strings(files)
	return files, nil
}

// v3GateScopeViolations returns the changed files outside approved_scope; in
// --repair mode any test file or test/build config is a violation as well.
func v3GateScopeViolations(changed, scope []string, repairMode bool) []string {
	var out []string
	for _, raw := range changed {
		norm := v3GateNormalizeRepoPath(raw)
		if norm == "" {
			continue
		}
		violation := !v3GateScopeContains(scope, norm)
		if repairMode && mgit.IsTestOrTestConfigFile(norm) {
			violation = true
		}
		if violation {
			out = append(out, norm)
		}
	}
	sort.Strings(out)
	return out
}

// v3GateScopeContains mirrors mgit.v3ScopeContains: exact file match or a
// directory prefix entry.
func v3GateScopeContains(scope []string, filePath string) bool {
	normFile := v3GateNormalizeRepoPath(filePath)
	for _, raw := range scope {
		norm := v3GateNormalizeRepoPath(raw)
		for strings.HasSuffix(norm, "/") && norm != "/" {
			norm = strings.TrimSuffix(norm, "/")
		}
		if norm == "" || norm == "." {
			continue
		}
		if norm == normFile || strings.HasPrefix(normFile, norm+"/") {
			return true
		}
	}
	return false
}

// v3GateFindings collects the hard-check violations of one submission.
type v3GateFindings struct {
	sensitive       []string
	large           []string
	credentials     []string
	conflictMarkers []string
	symlinkEscapes  []string
}

func (f v3GateFindings) rejectionError() error {
	parts := make([]string, 0, 5)
	if len(f.sensitive) > 0 {
		parts = append(parts, "sensitive paths: "+strings.Join(f.sensitive, ", "))
	}
	if len(f.symlinkEscapes) > 0 {
		parts = append(parts, "escaping symlinks: "+strings.Join(f.symlinkEscapes, ", "))
	}
	if len(f.large) > 0 {
		parts = append(parts, "files over 5MiB: "+strings.Join(f.large, ", "))
	}
	if len(f.conflictMarkers) > 0 {
		parts = append(parts, "conflict markers: "+strings.Join(f.conflictMarkers, ", "))
	}
	if len(f.credentials) > 0 {
		parts = append(parts, "high-confidence credentials: "+strings.Join(f.credentials, ", "))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrV3GateRejected, strings.Join(parts, "; "))
}

// v3GateScanChanges hard-checks the changed files: sensitive blacklist, symlink
// escapes, blobs over 5MiB, conflict markers and high-confidence credentials.
func v3GateScanChanges(repoAbs string, files []string) (v3GateFindings, error) {
	var findings v3GateFindings
	for _, raw := range files {
		norm := v3GateNormalizeRepoPath(raw)
		if norm == "" {
			continue
		}
		if mgit.IsForbiddenSensitivePath(norm) {
			findings.sensitive = append(findings.sensitive, norm)
			continue
		}
		full := filepath.Join(repoAbs, filepath.FromSlash(norm))
		if !v3GatePathInside(repoAbs, full) {
			return findings, fmt.Errorf("agentcli: changed path %q escapes %q", norm, repoAbs)
		}
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				continue // deleted file: nothing to size or scan
			}
			return findings, fmt.Errorf("agentcli: stat %q: %v", full, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(full)
			if linkErr != nil {
				return findings, fmt.Errorf("agentcli: readlink %q: %v", full, linkErr)
			}
			if v3GateSymlinkEscapes(target) {
				findings.symlinkEscapes = append(findings.symlinkEscapes, norm)
			}
			continue
		}
		if info.IsDir() {
			continue // submodule gitlink
		}
		if info.Size() > mgit.MaxDiffFileSize {
			findings.large = append(findings.large, norm)
			continue
		}
		data, readErr := os.ReadFile(full)
		if readErr != nil {
			return findings, fmt.Errorf("agentcli: read %q: %v", full, readErr)
		}
		if v3GateBinaryContent(data) {
			continue
		}
		if v3GateHasConflictMarkers(data) {
			findings.conflictMarkers = append(findings.conflictMarkers, norm)
		}
		if v3GateHasCredential(data) {
			findings.credentials = append(findings.credentials, norm)
		}
	}
	return findings, nil
}

// v3GateSymlinkEscapes mirrors mgit.isSymlinkEscape: absolute targets, home
// relative targets, drive letters and any upward traversal escape the repo.
func v3GateSymlinkEscapes(target string) bool {
	t := strings.TrimSpace(target)
	if t == "" {
		return false
	}
	norm := strings.ReplaceAll(t, "\\", "/")
	if strings.HasPrefix(norm, "/") || strings.HasPrefix(t, "~") {
		return true
	}
	if len(t) >= 2 && t[1] == ':' {
		return true
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func v3GateBinaryContent(data []byte) bool {
	n := len(data)
	if n > 8192 {
		n = 8192
	}
	return strings.IndexByte(string(data[:n]), 0) >= 0
}

var (
	v3GateConflictOpenRe  = regexp.MustCompile(`^<{7,}(?: |$)`)
	v3GateConflictCloseRe = regexp.MustCompile(`^>{7,}(?: |$)`)
)

// v3GateHasConflictMarkers detects unresolved merge conflict markers. The open
// (<<<<<<<) and close (>>>>>>>) markers are decisive; the middle marker
// (=======) only ever appears together with them in a real conflict and is
// deliberately not treated as a standalone marker so Markdown setext headings
// never false-positive.
func v3GateHasConflictMarkers(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if v3GateConflictOpenRe.MatchString(line) || v3GateConflictCloseRe.MatchString(line) {
			return true
		}
	}
	return false
}

// High-confidence credential patterns aligned with mgit.credentialPatterns.
var v3GateCredentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9]{24,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{20,}\b`),
}

func v3GateHasCredential(data []byte) bool {
	for _, re := range v3GateCredentialPatterns {
		if re.Match(data) {
			return true
		}
	}
	return false
}

// v3GateTailBuffer keeps only the last max bytes of a command's combined
// output so a runaway verify command cannot exhaust memory.
type v3GateTailBuffer struct {
	max int
	buf []byte
}

func (b *v3GateTailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max*2 {
		b.buf = append(b.buf[:0], b.buf[len(b.buf)-b.max:]...)
	}
	return len(p), nil
}

func (b *v3GateTailBuffer) tail() string {
	data := b.buf
	truncated := false
	if len(data) > b.max {
		data = data[len(data)-b.max:]
		truncated = true
	}
	for len(data) > 0 && !utf8.RuneStart(data[0]) {
		data = data[1:]
	}
	text := string(data)
	if truncated {
		text = v3GateTailMarker + text
	}
	return text
}

// v3GateRunCommands runs the approved verify commands sequentially in repoAbs
// and stops at the first non-zero exit code, returning its bounded log tail.
func v3GateRunCommands(ctx context.Context, repoAbs string, commands []string) (string, string, error) {
	for _, command := range commands {
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "cmd", "/C", command)
		} else {
			cmd = exec.CommandContext(ctx, "sh", "-c", command)
		}
		procutil.HideWindow(cmd)
		cmd.Dir = repoAbs
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		tail := &v3GateTailBuffer{max: v3GateLogTailBytes}
		cmd.Stdout = tail
		cmd.Stderr = tail
		if err := cmd.Run(); err != nil {
			text := tail.tail()
			return command, text, fmt.Errorf("%w: verify command %q failed in %q: %v: %s", ErrV3GateRejected, command, repoAbs, err, text)
		}
	}
	return "", "", nil
}

// v3GateCommit stages everything (git add -A) and creates a commit only when
// there is something staged, then returns the resulting HEAD SHA.
func v3GateCommit(ctx context.Context, repoAbs, message string) (string, error) {
	if add := runGit(ctx, repoAbs, "add", "-A"); !add.ok() {
		return "", add.failure("add", repoAbs)
	}
	staged := runGit(ctx, repoAbs, "diff", "--cached", "--name-only", "-z")
	if !staged.ok() {
		return "", staged.failure("diff --cached", repoAbs)
	}
	if strings.TrimSpace(strings.ReplaceAll(staged.stdout, "\x00", "")) != "" {
		if commit := runGit(ctx, repoAbs, "commit", "-m", message); !commit.ok() {
			return "", commit.failure("commit", repoAbs)
		}
	}
	head := runGit(ctx, repoAbs, "rev-parse", "--verify", "HEAD")
	if !head.ok() || head.out() == "" {
		return "", head.failure("rev-parse", repoAbs)
	}
	return head.out(), nil
}

// v3GateCommitMessage renders the fixed commit template: one subject line plus
// the MaesGate-Group / MaesGate-Task / MaesGate-Approval trailers.
func v3GateCommitMessage(subject, groupID, taskID, approvalID string) string {
	lines := []string{strings.TrimSpace(subject)}
	trailers := make([]string, 0, 3)
	if v := strings.TrimSpace(groupID); v != "" {
		trailers = append(trailers, "MaesGate-Group: "+v)
	}
	if v := strings.TrimSpace(taskID); v != "" {
		trailers = append(trailers, "MaesGate-Task: "+v)
	}
	if v := strings.TrimSpace(approvalID); v != "" {
		trailers = append(trailers, "MaesGate-Approval: "+v)
	}
	if len(trailers) > 0 {
		lines = append(lines, "", strings.Join(trailers, "\n"))
	}
	return strings.Join(lines, "\n")
}

func v3GateVerifySubject(opts VerifyGateOptions) string {
	if opts.RepairMode {
		scope := strings.TrimSpace(opts.StageID)
		if scope == "" {
			scope = "stage"
		}
		attempt := opts.Attempt
		if attempt <= 0 {
			attempt = 1
		}
		return fmt.Sprintf("fix(%s): repair attempt %d", scope, attempt)
	}
	scope := strings.TrimSpace(opts.TaskID)
	if scope == "" {
		scope = "task"
	}
	return fmt.Sprintf("feat(%s): submit verified changes", scope)
}

func v3GateArchitectSubject(opts ArchitectFinishOptions) string {
	scope := strings.TrimSpace(opts.TaskID)
	if scope == "" {
		scope = "task"
	}
	summary := v3GateSingleLine(opts.Summary)
	if summary == "" {
		return fmt.Sprintf("chore(%s): architect finish", scope)
	}
	return fmt.Sprintf("chore(%s): %s", scope, summary)
}

func v3GateSingleLine(text string) string {
	joined := strings.Join(strings.Fields(text), " ")
	if joined == "" {
		return ""
	}
	runes := []rune(joined)
	if len(runes) > v3GateMaxSubjectRunes {
		return string(runes[:v3GateMaxSubjectRunes])
	}
	return joined
}

// v3GatePush pushes HEAD to remoteRef with the v3 credential headers; an empty
// hubURL disables the push entirely.
func v3GatePush(ctx context.Context, repoAbs, hubURL, token, remoteRef string, headers PushHeaders) (string, error) {
	hubURL = strings.TrimSpace(hubURL)
	if hubURL == "" {
		return "", nil
	}
	remoteRef = strings.TrimSpace(remoteRef)
	if remoteRef == "" {
		return "", fmt.Errorf("agentcli: push remote ref is empty")
	}
	if err := PushExplicitRefWithHeaders(ctx, repoAbs, hubURL, token, "HEAD", remoteRef, headers); err != nil {
		return "", err
	}
	return remoteRef, nil
}
