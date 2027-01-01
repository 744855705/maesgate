package agentcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// defaultInfoExcludeEntries are the repository-private ignore entries MaesGate
// requires before creating .worktrees/ or .worktrace/. They are written to
// .git/info/exclude, never to the tracked .gitignore.
var defaultInfoExcludeEntries = []string{".worktrees/", ".worktrace/"}

// ErrInvalidExcludeEntry reports an exclude entry that would corrupt or inject
// into the line-oriented info/exclude file.
var ErrInvalidExcludeEntry = errors.New("agentcli: invalid info/exclude entry")

// The info/exclude critical section is a single small read-replace-write, so
// the lock budget is short and a lock is only considered abandoned after it
// has been untouched for a minute.
const (
	infoExcludeLockTimeout        = 15 * time.Second
	infoExcludeLockStaleAge       = 60 * time.Second
	infoExcludeLockInitialBackoff = 5 * time.Millisecond
	infoExcludeLockMaxBackoff     = 100 * time.Millisecond
)

// ResolveInfoExcludePath resolves the real info/exclude file of the repository
// containing repoDir via `git rev-parse --git-path info/exclude`. Git itself
// resolves linked worktrees and submodules to their shared git directory, so
// the same helper works for all of them.
func ResolveInfoExcludePath(ctx context.Context, repoDir string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	repoAbs, err := requireExistingDir(repoDir)
	if err != nil {
		return "", err
	}
	result := runGit(ctx, repoAbs, "rev-parse", "--git-path", "info/exclude")
	if !result.ok() || result.out() == "" {
		return "", fmt.Errorf("%w: %q (%s)", ErrNotGitRepository, repoAbs, result.detail())
	}
	path := result.out()
	if !filepath.IsAbs(path) {
		path = filepath.Join(repoAbs, path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("agentcli: resolve info/exclude %q: %v", path, err)
	}
	return filepath.Clean(abs), nil
}

// EnsureLocalInfoExclude idempotently appends the default ignore entries plus
// any extra entries to the repository-private info/exclude. Existing content
// (comments and already-present entries) is preserved verbatim. Writers are
// serialized with an O_CREATE|O_EXCL sibling lock file and the updated file is
// installed with an atomic rename.
func EnsureLocalInfoExclude(ctx context.Context, repoDir string, entries ...string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	wanted, err := normalizeExcludeEntries(entries)
	if err != nil {
		return err
	}
	excludePath, err := ResolveInfoExcludePath(ctx, repoDir)
	if err != nil {
		return err
	}
	infoDir := filepath.Dir(excludePath)
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		return fmt.Errorf("agentcli: create git info dir %q: %v", infoDir, err)
	}
	release, err := acquireInfoExcludeLock(ctx, excludePath+".lock")
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("agentcli: update info/exclude %q: %w", excludePath, err)
	}
	existing, err := os.ReadFile(excludePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("agentcli: read info/exclude %q: %v", excludePath, err)
	}
	content := string(existing)
	present := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		present[excludeEntryKey(trimmed)] = true
	}
	missing := make([]string, 0, len(wanted))
	for _, entry := range wanted {
		key := excludeEntryKey(entry)
		if present[key] {
			continue
		}
		present[key] = true
		missing = append(missing, entry)
	}
	if len(missing) == 0 {
		return nil
	}
	if content != "" && !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	content += strings.Join(missing, "\n") + "\n"
	perm := os.FileMode(0o644)
	if stat, statErr := os.Stat(excludePath); statErr == nil {
		perm = stat.Mode().Perm()
	}
	if err := writeFileAtomic(excludePath, []byte(content), perm); err != nil {
		return fmt.Errorf("agentcli: write info/exclude %q: %v", excludePath, err)
	}
	return nil
}

// normalizeExcludeEntries validates caller-supplied patterns, always includes
// the MaesGate defaults, and removes duplicates modulo a trailing slash.
func normalizeExcludeEntries(entries []string) ([]string, error) {
	candidates := make([]string, 0, len(defaultInfoExcludeEntries)+len(entries))
	candidates = append(candidates, defaultInfoExcludeEntries...)
	candidates = append(candidates, entries...)
	seen := make(map[string]bool, len(candidates))
	wanted := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			return nil, fmt.Errorf("%w: entry is empty", ErrInvalidExcludeEntry)
		}
		if strings.HasPrefix(entry, "#") {
			return nil, fmt.Errorf("%w: %q would be treated as a comment", ErrInvalidExcludeEntry, entry)
		}
		for _, r := range entry {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("%w: %q contains control characters", ErrInvalidExcludeEntry, entry)
			}
		}
		key := excludeEntryKey(entry)
		if key == "" {
			return nil, fmt.Errorf("%w: %q has no pattern", ErrInvalidExcludeEntry, entry)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		wanted = append(wanted, entry)
	}
	return wanted, nil
}

// excludeEntryKey treats patterns that differ only by trailing slashes as the
// same entry, matching git's directory-ignore semantics.
func excludeEntryKey(entry string) string {
	return strings.TrimRight(strings.TrimSpace(entry), "/")
}

// acquireInfoExcludeLock blocks until it owns lockPath or the attempt budget
// (timeout or ctx cancellation) is exhausted. Only locks older than the stale
// age are broken, and only the owner can release its own lock.
func acquireInfoExcludeLock(ctx context.Context, lockPath string) (func(), error) {
	token, err := randomHex(8)
	if err != nil {
		return nil, fmt.Errorf("agentcli: generate info/exclude lock token: %v", err)
	}
	deadline := time.Now().Add(infoExcludeLockTimeout)
	backoff := infoExcludeLockInitialBackoff
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("agentcli: acquire info/exclude lock %q: %w", lockPath, err)
		}
		locked, lockErr := createInfoExcludeLock(lockPath, token)
		if lockErr != nil {
			return nil, lockErr
		}
		if locked {
			return func() { releaseInfoExcludeLock(lockPath, token) }, nil
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > infoExcludeLockStaleAge {
			if removeErr := os.Remove(lockPath); removeErr == nil {
				continue
			}
		} else if statErr != nil && os.IsNotExist(statErr) {
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("agentcli: acquire info/exclude lock %q: timed out after %s", lockPath, infoExcludeLockTimeout)
		}
		delay := backoff
		if remaining := time.Until(deadline); remaining < delay {
			delay = remaining
		}
		if delay <= 0 {
			return nil, fmt.Errorf("agentcli: acquire info/exclude lock %q: timed out after %s", lockPath, infoExcludeLockTimeout)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("agentcli: acquire info/exclude lock %q: %w", lockPath, ctx.Err())
		case <-timer.C:
		}
		if backoff < infoExcludeLockMaxBackoff {
			backoff *= 2
			if backoff > infoExcludeLockMaxBackoff {
				backoff = infoExcludeLockMaxBackoff
			}
		}
	}
}

func createInfoExcludeLock(lockPath, token string) (bool, error) {
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("agentcli: create info/exclude lock %q: %v", lockPath, err)
	}
	_, writeErr := file.WriteString(token)
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(lockPath)
		if writeErr != nil {
			return false, fmt.Errorf("agentcli: write info/exclude lock %q: %v", lockPath, writeErr)
		}
		return false, fmt.Errorf("agentcli: close info/exclude lock %q: %v", lockPath, closeErr)
	}
	return true, nil
}

func releaseInfoExcludeLock(lockPath, token string) {
	data, err := os.ReadFile(lockPath)
	if err != nil || strings.TrimSpace(string(data)) != token {
		return
	}
	_ = os.Remove(lockPath)
}
