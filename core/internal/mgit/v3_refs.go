package mgit

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// Managed ref classification values returned by ClassifyManagedRef.
const (
	RefKindBase    = "base"
	RefKindGroup   = "group"
	RefKindMerged  = "merged"
	RefKindTask    = "task"
	RefKindWave    = "wave"
	RefKindRepair  = "repair"
	RefKindUnknown = "unknown"
)

const (
	// MaxDiffFileSize is the maximum allowed blob size (5 MiB) in server-side
	// commit diff inspections; strictly larger blobs are flagged.
	MaxDiffFileSize        int64 = 5 * 1024 * 1024
	maxCredentialScanBytes int64 = 5 * 1024 * 1024
)

var (
	// ErrCASConflict is returned when a compare-and-swap ref update fails
	// because the current ref tip does not match the expected old SHA.
	ErrCASConflict = errors.New("mgit: compare-and-swap ref conflict")
	// ErrMergedRefExists is returned when merged creation is attempted for a
	// group whose merged ref already exists.
	ErrMergedRefExists = errors.New("mgit: merged ref already exists")
)

// WaveTaskCommit identifies one verified task head commit to be mechanically
// merged into a wave staging ref.
type WaveTaskCommit struct {
	TaskID string `json:"task_id"`
	Commit string `json:"commit"`
	// CommitSHA is an optional alias used when Commit is left empty.
	CommitSHA string `json:"commit_sha,omitempty"`
}

// DiffInspection summarizes a tree-to-tree diff inspected directly inside a
// managed bare repository without creating any worktree.
type DiffInspection struct {
	BaseSHA         string           `json:"base_sha"`
	NewSHA          string           `json:"new_sha"`
	Files           []string         `json:"files"`
	ChangedFiles    []string         `json:"changed_files"`
	TestFiles       []string         `json:"test_files"`
	NonTestFiles    []string         `json:"non_test_files"`
	SensitiveFiles  []string         `json:"sensitive_files"`
	LargeFiles      []string         `json:"large_files"`
	CredentialFiles []string         `json:"credential_files"`
	SymlinkEscapes  []string         `json:"symlink_escapes"`
	FileSizes       map[string]int64 `json:"file_sizes"`
	HasSensitive    bool             `json:"has_sensitive"`
	HasLargeFiles   bool             `json:"has_large_files"`
	HasCredentials  bool             `json:"has_credentials"`
	HasTestFiles    bool             `json:"has_test_files"`
	Safe            bool             `json:"safe"`
}

// ProjectRepoID derives a stable project-level bare repository ID from the
// de-pathified project identity. Groups of the same project (same folder name
// plus sanitized remote URL, or folder name plus repo fingerprint when remote-free)
// share one bare repo and therefore pass ValidateRepoID.
func ProjectRepoID(folderName, normalizedRemoteURL, repoFingerprint string) string {
	slug := repoSlug(folderName)
	folder := strings.ToLower(folderBase(folderName))
	remote := strings.TrimSpace(SanitizeRemoteURL(normalizedRemoteURL))
	identity := folder + "\x00url:" + remote
	if remote == "" {
		identity = folder + "\x00fp:" + strings.TrimSpace(repoFingerprint)
	}
	sum := sha256.Sum256([]byte(identity))
	return "proj-" + slug + "-" + hex.EncodeToString(sum[:8])
}

func repoSlug(folderName string) string {
	name := strings.ToLower(folderBase(folderName))
	var b strings.Builder
	lastDash := true
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "repo"
	}
	return slug
}

// GroupMainRef returns refs/heads/maesgate/<gid>/group (the group total branch).
func GroupMainRef(groupID string) string {
	return MaesGateRefPrefix + groupID + "/group"
}

// GroupMergedRef returns refs/heads/maesgate/<gid>/merged (the final merged branch).
func GroupMergedRef(groupID string) string {
	return MaesGateRefPrefix + groupID + "/merged"
}

// WaveBranchRef returns refs/heads/maesgate/<gid>/wave/<sid>/<w>.
func WaveBranchRef(groupID, stageID string, waveNum int) string {
	return MaesGateRefPrefix + groupID + "/wave/" + stageID + "/" + strconv.Itoa(waveNum)
}

// RepairBranchRef returns refs/heads/maesgate/<gid>/repair/<sid>/<attempt>.
func RepairBranchRef(groupID, stageID string, attempt int) string {
	return MaesGateRefPrefix + groupID + "/repair/" + stageID + "/" + strconv.Itoa(attempt)
}

// ParseGroupMainRef parses refs/heads/maesgate/<gid>/group.
func ParseGroupMainRef(ref string) (groupID string, ok bool) {
	if !strings.HasPrefix(ref, MaesGateRefPrefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, MaesGateRefPrefix), "/")
	if len(parts) != 2 || parts[1] != "group" || !validRefComponent(parts[0]) {
		return "", false
	}
	return parts[0], true
}

// ParseMergedRef parses refs/heads/maesgate/<gid>/merged.
func ParseMergedRef(ref string) (groupID string, ok bool) {
	if !strings.HasPrefix(ref, MaesGateRefPrefix) {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(ref, MaesGateRefPrefix), "/")
	if len(parts) != 2 || parts[1] != "merged" || !validRefComponent(parts[0]) {
		return "", false
	}
	return parts[0], true
}

// ParseWaveRef parses refs/heads/maesgate/<gid>/wave/<sid>/<w>.
func ParseWaveRef(ref string) (groupID, stageID string, waveNum int, ok bool) {
	parts, found := splitManagedSuffix(ref)
	if !found || len(parts) != 4 || parts[1] != "wave" || !validRefComponent(parts[0]) || !validRefComponent(parts[2]) {
		return "", "", 0, false
	}
	n, convErr := strconv.Atoi(parts[3])
	if convErr != nil || n < 0 || strconv.Itoa(n) != parts[3] {
		return "", "", 0, false
	}
	return parts[0], parts[2], n, true
}

// ParseRepairRef parses refs/heads/maesgate/<gid>/repair/<sid>/<attempt>.
func ParseRepairRef(ref string) (groupID, stageID string, attempt int, ok bool) {
	parts, found := splitManagedSuffix(ref)
	if !found || len(parts) != 4 || parts[1] != "repair" || !validRefComponent(parts[0]) || !validRefComponent(parts[2]) {
		return "", "", 0, false
	}
	n, convErr := strconv.Atoi(parts[3])
	if convErr != nil || n < 0 || strconv.Itoa(n) != parts[3] {
		return "", "", 0, false
	}
	return parts[0], parts[2], n, true
}

func splitManagedSuffix(ref string) ([]string, bool) {
	if !strings.HasPrefix(ref, MaesGateRefPrefix) {
		return nil, false
	}
	return strings.Split(strings.TrimPrefix(ref, MaesGateRefPrefix), "/"), true
}

// ClassifyManagedRef classifies ref into base, group, merged, task, wave, repair
// or unknown.
func ClassifyManagedRef(ref string) string {
	if _, ok := ParseBaseRef(ref); ok {
		return RefKindBase
	}
	if _, ok := ParseGroupMainRef(ref); ok {
		return RefKindGroup
	}
	if _, ok := ParseMergedRef(ref); ok {
		return RefKindMerged
	}
	if _, _, ok := ParseTaskRef(ref); ok {
		return RefKindTask
	}
	if _, _, _, ok := ParseWaveRef(ref); ok {
		return RefKindWave
	}
	if _, _, _, ok := ParseRepairRef(ref); ok {
		return RefKindRepair
	}
	return RefKindUnknown
}

// InitGroupRefs atomically creates the read-only base ref exactly once from the
// all-zero OID and initializes the group ref to baseCommit. Repeating the call
// with the same baseCommit is idempotent (an already advanced group tip is left
// untouched); an existing base pointing at a different commit is refused.
func (s *Store) InitGroupRefs(ctx context.Context, repoID, gid, baseCommit string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if !validRefComponent(gid) {
		return fmt.Errorf("%w: invalid group id %q", ErrInvalidRef, gid)
	}
	if err := validateSHA(baseCommit); err != nil {
		return err
	}
	if _, err := s.EnsureRepo(ctx, repoID); err != nil {
		return err
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return err
	}
	baseFull, err := s.ResolveRef(ctx, repoID, baseCommit)
	if err != nil {
		return fmt.Errorf("mgit: base commit %q missing in %q: %w", baseCommit, repoID, err)
	}

	baseRef := GroupBaseRef(gid)
	groupRef := GroupMainRef(gid)
	curBase, baseErr := s.ResolveRef(ctx, repoID, baseRef)
	if baseErr != nil && !errors.Is(baseErr, ErrRefNotFound) {
		return baseErr
	}
	if baseErr == nil && !strings.EqualFold(curBase, baseFull) {
		return fmt.Errorf("%w: %s already points to %s (refusing %s)", ErrBaseRefProtected, baseRef, curBase, baseFull)
	}
	curGroup, groupErr := s.ResolveRef(ctx, repoID, groupRef)
	if groupErr != nil && !errors.Is(groupErr, ErrRefNotFound) {
		return groupErr
	}

	var stdin strings.Builder
	if baseErr == nil {
		stdin.WriteString("verify " + baseRef + " " + curBase + "\n")
	} else {
		stdin.WriteString("create " + baseRef + " " + baseFull + "\n")
	}
	if groupErr == nil {
		// Never regress an already advanced group ref on idempotent replay.
		stdin.WriteString("verify " + groupRef + " " + curGroup + "\n")
	} else {
		stdin.WriteString("create " + groupRef + " " + baseFull + "\n")
	}
	if _, stderr, err := runGitBare(ctx, repoDir, []byte(stdin.String()), nil, "update-ref", "--stdin"); err != nil {
		return fmt.Errorf("%w: init group refs for %s: %s", ErrCASConflict, gid, strings.TrimSpace(stderr))
	}
	return nil
}

// AdvanceGroupRefCAS verifies that expectedOldSHA is an ancestor of newSHA and
// then atomically advances refs/heads/maesgate/<gid>/group via git update-ref CAS.
func (s *Store) AdvanceGroupRefCAS(ctx context.Context, repoID, gid, expectedOldSHA, newSHA string) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if !validRefComponent(gid) {
		return fmt.Errorf("%w: invalid group id %q", ErrInvalidRef, gid)
	}
	if err := validateSHA(expectedOldSHA); err != nil {
		return err
	}
	if err := validateSHA(newSHA); err != nil {
		return err
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return err
	}
	oldFull, err := s.ResolveRef(ctx, repoID, expectedOldSHA)
	if err != nil {
		return fmt.Errorf("mgit: expectedOldSHA %q not found: %w", expectedOldSHA, err)
	}
	newFull, err := s.ResolveRef(ctx, repoID, newSHA)
	if err != nil {
		return fmt.Errorf("mgit: newSHA %q not found: %w", newSHA, err)
	}
	anc, err := s.IsAncestor(ctx, repoID, oldFull, newFull)
	if err != nil {
		return err
	}
	if !anc {
		return fmt.Errorf("%w: expectedOldSHA %s is not an ancestor of newSHA %s", ErrForcePushRejected, oldFull, newFull)
	}
	ref := GroupMainRef(gid)
	if _, stderr, err := runGitBare(ctx, repoDir, nil, nil, "update-ref", ref, newFull, oldFull); err != nil {
		return fmt.Errorf("%w: advance %s from %s to %s: %s", ErrCASConflict, ref, oldFull, newFull, strings.TrimSpace(stderr))
	}
	return nil
}

// CreateMergedRefDeterministic creates refs/heads/maesgate/<gid>/merged pointing
// at the current group HEAD using pure git commands (0 Token). It verifies that
// base is an ancestor of group and refuses to overwrite an existing merged ref.
func (s *Store) CreateMergedRefDeterministic(ctx context.Context, repoID, gid string) (string, error) {
	if err := ctxErr(ctx); err != nil {
		return "", err
	}
	if !validRefComponent(gid) {
		return "", fmt.Errorf("%w: invalid group id %q", ErrInvalidRef, gid)
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", err
	}
	baseSHA, err := s.ResolveRef(ctx, repoID, GroupBaseRef(gid))
	if err != nil {
		return "", fmt.Errorf("mgit: resolve group base ref: %w", err)
	}
	groupSHA, err := s.ResolveRef(ctx, repoID, GroupMainRef(gid))
	if err != nil {
		return "", fmt.Errorf("mgit: resolve group main ref: %w", err)
	}
	mergedRef := GroupMergedRef(gid)
	if _, err := s.ResolveRef(ctx, repoID, mergedRef); err == nil {
		return "", fmt.Errorf("%w: %s", ErrMergedRefExists, mergedRef)
	} else if !errors.Is(err, ErrRefNotFound) {
		return "", err
	}
	anc, err := s.IsAncestor(ctx, repoID, baseSHA, groupSHA)
	if err != nil {
		return "", err
	}
	if !anc {
		return "", fmt.Errorf("%w: base %s is not an ancestor of group %s", ErrForcePushRejected, baseSHA, groupSHA)
	}
	zeroOID := strings.Repeat("0", 40)
	if _, stderr, err := runGitBare(ctx, repoDir, nil, nil, "update-ref", mergedRef, groupSHA, zeroOID); err != nil {
		return "", fmt.Errorf("%w: create %s: %s", ErrMergedRefExists, mergedRef, strings.TrimSpace(stderr))
	}
	return groupSHA, nil
}

// MergeTasksIntoWaveRef mechanically merges commits in order starting from
// waveBaseSHA inside the bare repository (git merge-tree --write-tree +
// commit-tree, never creating a worktree) and writes the final commit to
// wave/<sid>/<waveNum> via CAS. On a real conflict it leaves the wave ref
// completely untouched and returns ErrMergeConflict plus the conflicted files.
func (s *Store) MergeTasksIntoWaveRef(ctx context.Context, repoID, gid, sid string, waveNum int, waveBaseSHA string, commits []WaveTaskCommit) (string, []string, error) {
	if err := ctxErr(ctx); err != nil {
		return "", nil, err
	}
	if !validRefComponent(gid) || !validRefComponent(sid) || waveNum < 0 {
		return "", nil, fmt.Errorf("%w: invalid wave identity gid=%q sid=%q wave=%d", ErrInvalidRef, gid, sid, waveNum)
	}
	if err := validateSHA(waveBaseSHA); err != nil {
		return "", nil, err
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return "", nil, err
	}
	current, err := s.ResolveRef(ctx, repoID, waveBaseSHA)
	if err != nil {
		return "", nil, fmt.Errorf("mgit: wave base %q missing: %w", waveBaseSHA, err)
	}

	for i, item := range commits {
		commitArg := item.Commit
		if strings.TrimSpace(commitArg) == "" {
			commitArg = item.CommitSHA
		}
		if err := validateSHA(commitArg); err != nil {
			return "", nil, err
		}
		taskSHA, err := s.ResolveRef(ctx, repoID, commitArg)
		if err != nil {
			return "", nil, fmt.Errorf("mgit: task commit %q missing: %w", commitArg, err)
		}
		already, err := s.IsAncestor(ctx, repoID, taskSHA, current)
		if err != nil {
			return "", nil, err
		}
		if already {
			continue
		}
		canFF, err := s.IsAncestor(ctx, repoID, current, taskSHA)
		if err != nil {
			return "", nil, err
		}
		if canFF {
			current = taskSHA
			continue
		}

		mtOut, stderr, mtErr := runGitBare(ctx, repoDir, nil, nil,
			"merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", current, taskSHA)
		if mtErr != nil {
			var exitErr *exec.ExitError
			if errors.As(mtErr, &exitErr) && exitErr.ExitCode() == 1 {
				files := parseMergeTreeConflictFiles(mtOut)
				if files == nil {
					files = []string{}
				}
				label := item.TaskID
				if label == "" {
					label = strconv.Itoa(i)
				}
				return "", files, fmt.Errorf("%w: task %s conflicts merging into wave %s/%s/%d (%s)",
					ErrMergeConflict, label, gid, sid, waveNum, strings.Join(files, ", "))
			}
			return "", nil, fmt.Errorf("mgit: merge-tree %s + %s: %w: %s", current, taskSHA, mtErr, strings.TrimSpace(stderr))
		}
		treeSHA := parseMergeTreeSHA(mtOut)
		if err := validateSHA(treeSHA); err != nil {
			return "", nil, fmt.Errorf("mgit: invalid merge-tree tree output %q: %w", treeSHA, err)
		}
		label := item.TaskID
		if label == "" {
			label = strconv.Itoa(i)
		}
		msg := fmt.Sprintf("maesgate: merge task %s into wave %s/%s/%d", label, gid, sid, waveNum)
		ctOut, ctErr, err := runGitBare(ctx, repoDir, nil, map[string]string{
			"GIT_AUTHOR_NAME":     "MaesGate",
			"GIT_AUTHOR_EMAIL":    "maesgate@local",
			"GIT_COMMITTER_NAME":  "MaesGate",
			"GIT_COMMITTER_EMAIL": "maesgate@local",
		}, "commit-tree", treeSHA, "-p", current, "-p", taskSHA, "-m", msg)
		if err != nil {
			return "", nil, fmt.Errorf("mgit: commit-tree for wave: %w: %s", err, strings.TrimSpace(ctErr))
		}
		current = strings.TrimSpace(ctOut)
		if err := validateSHA(current); err != nil {
			return "", nil, fmt.Errorf("mgit: invalid commit-tree SHA %q: %w", current, err)
		}
	}

	waveRef := WaveBranchRef(gid, sid, waveNum)
	if err := validateRefName(waveRef); err != nil {
		return "", nil, err
	}
	oldOID := strings.Repeat("0", 40)
	if tip, tipErr := s.ResolveRef(ctx, repoID, waveRef); tipErr == nil {
		oldOID = tip
	} else if !errors.Is(tipErr, ErrRefNotFound) {
		return "", nil, tipErr
	}
	if _, stderr, err := runGitBare(ctx, repoDir, nil, nil, "update-ref", waveRef, current, oldOID); err != nil {
		return "", nil, fmt.Errorf("%w: write %s: %s", ErrCASConflict, waveRef, strings.TrimSpace(stderr))
	}
	return current, nil, nil
}

// InvalidateWaveRef deletes ONLY the wave staging ref wave/<sid>/<waveNum>
// (for example on request-rework). It is structurally incapable of deleting
// base, group, merged, task or repair refs.
func (s *Store) InvalidateWaveRef(ctx context.Context, repoID, gid, sid string, waveNum int) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if !validRefComponent(gid) || !validRefComponent(sid) || waveNum < 0 {
		return fmt.Errorf("%w: invalid wave identity gid=%q sid=%q wave=%d", ErrRefNotAllowed, gid, sid, waveNum)
	}
	ref := WaveBranchRef(gid, sid, waveNum)
	if err := validateRefName(ref); err != nil {
		return err
	}
	if ClassifyManagedRef(ref) != RefKindWave {
		return fmt.Errorf("%w: refusing to delete non-wave ref %q", ErrRefNotAllowed, ref)
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return err
	}
	if _, resolveErr := s.ResolveRef(ctx, repoID, ref); errors.Is(resolveErr, ErrRefNotFound) {
		return nil
	}
	if _, stderr, err := runGitBare(ctx, repoDir, nil, nil, "update-ref", "-d", ref); err != nil {
		return fmt.Errorf("mgit: delete wave ref %q: %s", ref, strings.TrimSpace(stderr))
	}
	return nil
}

// InspectCommitDiff inspects the tree diff baseSHA..newSHA inside the bare repo
// without creating any worktree. It reports all changed files, test/test-config
// files vs business files, sensitive blacklist matches, files larger than 5 MiB,
// high-confidence credential matches and symlink escapes. Policy decisions are
// left to callers via the populated fields and Safe flag; error is non-nil only
// when the diff could not be computed.
func (s *Store) InspectCommitDiff(ctx context.Context, repoID, baseSHA, newSHA string) (DiffInspection, error) {
	res := DiffInspection{
		Files:           []string{},
		ChangedFiles:    []string{},
		TestFiles:       []string{},
		NonTestFiles:    []string{},
		SensitiveFiles:  []string{},
		LargeFiles:      []string{},
		CredentialFiles: []string{},
		SymlinkEscapes:  []string{},
		FileSizes:       map[string]int64{},
	}
	if err := ctxErr(ctx); err != nil {
		return res, err
	}
	repoDir, err := s.requireRepo(repoID)
	if err != nil {
		return res, err
	}
	baseFull, err := s.ResolveRef(ctx, repoID, baseSHA)
	if err != nil {
		return res, fmt.Errorf("mgit: resolve diff base %q: %w", baseSHA, err)
	}
	newFull, err := s.ResolveRef(ctx, repoID, newSHA)
	if err != nil {
		return res, fmt.Errorf("mgit: resolve diff head %q: %w", newSHA, err)
	}
	res.BaseSHA = baseFull
	res.NewSHA = newFull

	out, stderr, err := runGitBare(ctx, repoDir, nil, nil,
		"diff", "--name-status", "--no-renames", "--no-color", "-z", baseFull, newFull)
	if err != nil {
		return res, fmt.Errorf("mgit: git diff in %q: %w: %s", repoID, err, strings.TrimSpace(stderr))
	}
	paths := parseNameStatusZ(out)

	entries, _, lsErr := runGitBare(ctx, repoDir, nil, nil, "ls-tree", "-r", "-l", "-z", newFull)
	if lsErr != nil {
		return res, fmt.Errorf("mgit: git ls-tree in %q: %w", repoID, lsErr)
	}
	treeMap := parseLsTreeLZ(entries)

	seenTest := map[string]bool{}
	seenNonTest := map[string]bool{}
	seenSensitive := map[string]bool{}
	seenLarge := map[string]bool{}
	seenCred := map[string]bool{}
	seenLink := map[string]bool{}

	for _, p := range paths {
		res.Files = append(res.Files, p)
		res.ChangedFiles = append(res.ChangedFiles, p)
		if IsForbiddenSensitivePath(p) && !seenSensitive[p] {
			seenSensitive[p] = true
			res.SensitiveFiles = append(res.SensitiveFiles, p)
		}
		if IsTestOrTestConfigFile(p) {
			if !seenTest[p] {
				seenTest[p] = true
				res.TestFiles = append(res.TestFiles, p)
			}
		} else if !seenNonTest[p] {
			seenNonTest[p] = true
			res.NonTestFiles = append(res.NonTestFiles, p)
		}

		info, exists := treeMap[p]
		if !exists {
			// Deleted files have no new blob size or content to scan.
			res.FileSizes[p] = 0
			continue
		}
		res.FileSizes[p] = info.size
		if info.size > MaxDiffFileSize && !seenLarge[p] {
			seenLarge[p] = true
			res.LargeFiles = append(res.LargeFiles, p)
		}
		if info.size < 0 || info.size > maxCredentialScanBytes {
			continue
		}
		blob, blobErr := runGitBytes(ctx, repoDir, "cat-file", "blob", info.oid)
		if blobErr != nil {
			return res, blobErr
		}
		if info.mode == "120000" && isSymlinkEscape(string(blob)) && !seenLink[p] {
			seenLink[p] = true
			res.SymlinkEscapes = append(res.SymlinkEscapes, p)
		}
		if !isBinaryContent(blob) && containsHighConfidenceCredential(blob) && !seenCred[p] {
			seenCred[p] = true
			res.CredentialFiles = append(res.CredentialFiles, p)
		}
	}

	res.HasSensitive = len(res.SensitiveFiles) > 0
	res.HasLargeFiles = len(res.LargeFiles) > 0
	res.HasCredentials = len(res.CredentialFiles) > 0
	res.HasTestFiles = len(res.TestFiles) > 0
	res.Safe = !res.HasSensitive && !res.HasLargeFiles && !res.HasCredentials && len(res.SymlinkEscapes) == 0
	return res, nil
}

// IsForbiddenSensitivePath reports whether path matches the sensitive blacklist
// (.git/**, .env*, *.key, *.pem, .worktrees/**, .worktrace/**) or path traversal.
func IsForbiddenSensitivePath(filePath string) bool {
	norm := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	if norm == "" {
		return false
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return true
		}
	}
	norm = normalizeRepoPath(filePath)
	if norm == "" {
		return false
	}
	segments := strings.Split(norm, "/")
	for _, seg := range segments {
		lowerSeg := strings.ToLower(seg)
		if lowerSeg == ".git" || lowerSeg == ".worktrees" || lowerSeg == ".worktrace" {
			return true
		}
	}
	base := strings.ToLower(segments[len(segments)-1])
	if strings.HasPrefix(base, ".env") {
		return true
	}
	if strings.HasSuffix(base, ".key") || strings.HasSuffix(base, ".pem") {
		return true
	}
	return false
}

// IsTestOrTestConfigFile reports whether path is a test file or a test runner /
// build test configuration script (*_test.*, *.test.*, *.spec.*, test/**, tests/**,
// Makefile, package.json, go.mod, pyproject.toml, pytest.ini, vitest.config.*,
// jest.config.*, etc.).
func IsTestOrTestConfigFile(filePath string) bool {
	norm := normalizeRepoPath(filePath)
	if norm == "" {
		return false
	}
	segments := strings.Split(norm, "/")
	for _, seg := range segments[:len(segments)-1] {
		switch strings.ToLower(seg) {
		case "test", "tests", "__tests__", "testdata":
			return true
		}
	}
	base := strings.ToLower(segments[len(segments)-1])
	switch base {
	case "makefile", "gnumakefile", "package.json", "go.mod", "pyproject.toml", "pytest.ini", "tox.ini":
		return true
	}
	for _, prefix := range []string{"vitest.config.", "jest.config.", "playwright.config."} {
		if strings.HasPrefix(base, prefix) {
			return true
		}
	}
	if idx := strings.LastIndexByte(base, '.'); idx > 0 && strings.HasSuffix(base[:idx], "_test") {
		return true
	}
	if strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return true
	}
	return false
}

// runGitBare runs git -C repoDir ... with sanitized gitEnv and optional stdin.
func runGitBare(ctx context.Context, repoDir string, stdin []byte, env map[string]string, args ...string) (string, string, error) {
	if err := ctxErr(ctx); err != nil {
		return "", "", err
	}
	fullArgs := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = gitEnv(env)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && ctxErr(ctx) != nil {
		return stdout.String(), stderr.String(), ctxErr(ctx)
	}
	return stdout.String(), stderr.String(), err
}

func runGitBytes(ctx context.Context, repoDir string, args ...string) ([]byte, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	fullArgs := append([]string{"-C", repoDir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Env = gitEnv(nil)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctxErr(ctx) != nil {
			return nil, ctxErr(ctx)
		}
		return nil, fmt.Errorf("mgit: git %v failed: %w: %s", args, err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func parseNameStatusZ(out string) []string {
	fields := strings.Split(out, "\x00")
	paths := make([]string, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "" {
			continue
		}
		paths = append(paths, fields[i+1])
	}
	return paths
}

type lsTreeEntry struct {
	mode string
	oid  string
	size int64
}

func parseLsTreeLZ(raw string) map[string]lsTreeEntry {
	res := make(map[string]lsTreeEntry)
	for _, rec := range strings.Split(raw, "\x00") {
		if rec == "" {
			continue
		}
		tab := strings.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		meta := strings.Fields(rec[:tab])
		filePath := rec[tab+1:]
		if len(meta) < 4 || filePath == "" {
			continue
		}
		size := int64(-1)
		if meta[3] != "-" {
			if v, err := strconv.ParseInt(meta[3], 10, 64); err == nil {
				size = v
			}
		}
		res[filePath] = lsTreeEntry{mode: meta[0], oid: meta[2], size: size}
	}
	return res
}

func isSymlinkEscape(target string) bool {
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

func isBinaryContent(b []byte) bool {
	n := len(b)
	if n > 8192 {
		n = 8192
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

// High-confidence credential patterns chosen for near-zero false positives.
var credentialPatterns = []*regexp.Regexp{
	regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |PGP )?PRIVATE KEY-----`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{30,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-)?[A-Za-z0-9]{24,}\b`),
	regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{20,}\b`),
}

func containsHighConfidenceCredential(b []byte) bool {
	for _, re := range credentialPatterns {
		if re.Match(b) {
			return true
		}
	}
	return false
}
