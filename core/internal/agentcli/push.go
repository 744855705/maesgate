package agentcli

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	pushGroupIDHeader     = "X-Maesgate-Group-Id"
	pushTaskIDHeader      = "X-Maesgate-Task-Id"
	pushMergeTaskIDHeader = "X-Maesgate-Merge-Task-Id"
	pushMergeGrantHeader  = "X-Maesgate-Merge-Grant"
)

// ErrInvalidPushHeader reports a malformed or incomplete data-plane push
// header. Such values are rejected before any git process is started.
var ErrInvalidPushHeader = errors.New("agentcli: invalid push header")

// PushHeaders carries optional MaesGate authorization headers for a Managed
// Git push. Values are passed only as -c http.extraHeader=... arguments and
// are never persisted into .git/config.
type PushHeaders struct {
	GroupID     string
	TaskID      string
	MergeTaskID string
	MergeGrant  string
}

func (h PushHeaders) normalized() (PushHeaders, error) {
	norm := PushHeaders{
		GroupID:     strings.TrimSpace(h.GroupID),
		TaskID:      strings.TrimSpace(h.TaskID),
		MergeTaskID: strings.TrimSpace(h.MergeTaskID),
		MergeGrant:  strings.TrimSpace(h.MergeGrant),
	}
	if (norm.MergeTaskID == "") != (norm.MergeGrant == "") {
		return PushHeaders{}, fmt.Errorf("%w: merge-task and merge-grant must be provided together", ErrInvalidPushHeader)
	}
	values := []struct {
		name  string
		value string
	}{
		{pushGroupIDHeader, norm.GroupID},
		{pushTaskIDHeader, norm.TaskID},
		{pushMergeTaskIDHeader, norm.MergeTaskID},
		{pushMergeGrantHeader, norm.MergeGrant},
	}
	for _, item := range values {
		if err := validatePushHeaderValue(item.name, item.value); err != nil {
			return PushHeaders{}, err
		}
	}
	return norm, nil
}

func validatePushHeaderValue(name, value string) error {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: %s contains control characters", ErrInvalidPushHeader, name)
		}
	}
	return nil
}

// authConfigValue builds the command-line-only git config value used for
// Node Token authentication. Passing it via -c keeps the token out of
// .git/config, remotes and the environment.
func authConfigValue(token string) string {
	return "http.extraHeader=Authorization: Bearer " + token
}

func redactSecret(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "***")
}

// redactedGitFailure formats a git failure without leaking the Node Token or
// merge grant that may appear in command arguments or git diagnostics.
func redactedGitFailure(result gitResult, action, dir string, secrets ...string) error {
	args := make([]string, len(result.args))
	for i, arg := range result.args {
		redacted := arg
		for _, secret := range secrets {
			redacted = redactSecret(redacted, secret)
		}
		args[i] = redacted
	}
	detail := result.detail()
	for _, secret := range secrets {
		detail = redactSecret(detail, secret)
	}
	return fmt.Errorf("agentcli: %s failed in %q (git %s): %s", action, dir, strings.Join(args, " "), detail)
}

func validateLocalRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: local ref is empty", ErrInvalidRef)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: local ref %q must not start with '-'", ErrInvalidRef, ref)
	}
	if strings.ContainsAny(ref, " \t\r\n:") {
		return fmt.Errorf("%w: local ref %q contains whitespace or ':'", ErrInvalidRef, ref)
	}
	if ref == "HEAD" {
		return nil
	}
	if isHexObjectID(ref) {
		return nil
	}
	return validateBranchName(ref)
}

func validateRemoteRef(ref string) error {
	if ref == "" {
		return fmt.Errorf("%w: remote ref is empty", ErrInvalidRef)
	}
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("%w: remote ref %q must be a full ref starting with refs/", ErrInvalidRef, ref)
	}
	if strings.HasPrefix(ref, "-") {
		return fmt.Errorf("%w: remote ref %q must not start with '-'", ErrInvalidRef, ref)
	}
	return validateBranchName(ref)
}

func isHexObjectID(value string) bool {
	if len(value) < 7 || len(value) > 64 {
		return false
	}
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

// PushExplicitRef pushes localRef to remoteRef on hubGitURL using an explicit
// URL and refspec with the Node Token supplied only via -c http.extraHeader. It
// never modifies .git/config, remotes, origin or hooks.
func PushExplicitRef(ctx context.Context, repoDir, hubGitURL, token, localRef, remoteRef string) error {
	return PushExplicitRefWithHeaders(ctx, repoDir, hubGitURL, token, localRef, remoteRef, PushHeaders{})
}

// PushExplicitRefWithHeaders pushes localRef to remoteRef while injecting the
// optional binding and merge-grant headers into the git HTTP request. Header
// values flow only through -c http.extraHeader so .git/config, remotes and the
// environment stay untouched; the token and merge grant are redacted from any
// returned error.
func PushExplicitRefWithHeaders(ctx context.Context, repoDir, hubGitURL, token, localRef, remoteRef string, headers PushHeaders) error {
	if ctx == nil {
		ctx = context.Background()
	}
	abs, err := requireExistingDir(repoDir)
	if err != nil {
		return err
	}
	if !isGitWorkTree(ctx, abs) {
		return fmt.Errorf("%w: %q", ErrNotGitRepository, abs)
	}
	hubGitURL, err = validateRemoteURL(hubGitURL)
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	localRef = strings.TrimSpace(localRef)
	remoteRef = strings.TrimSpace(remoteRef)
	if err := validateLocalRef(localRef); err != nil {
		return err
	}
	if err := validateRemoteRef(remoteRef); err != nil {
		return err
	}
	norm, err := headers.normalized()
	if err != nil {
		return err
	}
	args := make([]string, 0, 12)
	if token != "" {
		args = append(args, "-c", authConfigValue(token))
	}
	for _, header := range []struct {
		name  string
		value string
	}{
		{pushGroupIDHeader, norm.GroupID},
		{pushTaskIDHeader, norm.TaskID},
		{pushMergeTaskIDHeader, norm.MergeTaskID},
		{pushMergeGrantHeader, norm.MergeGrant},
	} {
		if header.value == "" {
			continue
		}
		args = append(args, "-c", "http.extraHeader="+header.name+": "+header.value)
	}
	args = append(args, "push", "--porcelain", hubGitURL, localRef+":"+remoteRef)
	result := runGit(ctx, abs, args...)
	if !result.ok() {
		return redactedGitFailure(result, "explicit push", abs, token, norm.MergeGrant)
	}
	return nil
}
