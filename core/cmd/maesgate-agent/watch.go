package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/maesgate/core/internal/agentcli"
)

const (
	watchExitTimeout     = 124
	watchExitUnreachable = 125

	defaultWatchTimeoutSec = 3600
	defaultWatchMaxRetries = 3
	defaultWatchRetryDelay = 100 * time.Millisecond
	watchHistoryReqTimeout = 10 * time.Second
)

// architectWatchEventStatuses defines the exact set of group events that wake
// an architect watcher and their normalized status values.
var architectWatchEventStatuses = map[string]string{
	"plan_submitted":      "pending_approval",
	"verify_submitted":    "pending_verify",
	"executor_question":   "executor_question",
	"session_stalled":     "session_stalled",
	"task_escalated":      "escalated",
	"group_pending_merge": "pending_merge",
	"group_done":          "group_done",
}

type watchOptions struct {
	groupID    string
	once       bool
	sinceSeq   int64
	timeoutSec int
}

type watchEvent struct {
	Seq       int64  `json:"seq"`
	GroupID   string `json:"group_id"`
	TaskID    string `json:"task_id"`
	EventType string `json:"event_type"`
	Status    string `json:"status"`
}

type watchHit struct {
	OK        bool   `json:"ok"`
	GroupID   string `json:"group_id"`
	TaskID    string `json:"task_id"`
	EventType string `json:"event_type"`
	Status    string `json:"status"`
	Seq       int64  `json:"seq"`
}

type watchProtocolError struct {
	err error
}

func (e *watchProtocolError) Error() string { return e.err.Error() }
func (e *watchProtocolError) Unwrap() error { return e.err }

type watchUnreachableError struct {
	err error
}

func (e *watchUnreachableError) Error() string { return e.err.Error() }
func (e *watchUnreachableError) Unwrap() error { return e.err }

func normalizeWatchEventStatus(eventType string) (string, bool) {
	status, ok := architectWatchEventStatuses[strings.TrimSpace(eventType)]
	return status, ok
}

func cmdTaskWatch(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task watch")
	group := fs.String("group", "", "任务组 ID")
	once := fs.Bool("once", true, "单次等待模式，命中第一条目标事件后输出并退出")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "架构师身份 ID")
	sinceSeq := fs.Int64("since-seq", 0, "起始事件序号")
	timeout := fs.Int("timeout", defaultWatchTimeoutSec, "等待超时秒数（超时退出码 124）")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("task watch does not accept positional arguments")
	}
	if err := requireString("group", *group); err != nil {
		return err
	}
	if err := requireString("hub", *hub); err != nil {
		return err
	}
	if err := requireString("agent", *agent); err != nil {
		return err
	}
	if *sinceSeq < 0 {
		return fmt.Errorf("--since-seq must be a non-negative integer")
	}
	if *timeout <= 0 {
		return fmt.Errorf("--timeout must be a positive integer")
	}

	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	if target.Agent.Role != agentcli.RoleArchitect {
		return fmt.Errorf("task watch requires architect role, got %q", target.Agent.Role)
	}

	return e.watchGroup(ctx, target, watchOptions{
		groupID:    strings.TrimSpace(*group),
		once:       *once,
		sinceSeq:   *sinceSeq,
		timeoutSec: *timeout,
	})
}

func (e *env) watchGroup(ctx context.Context, target *hubTarget, opts watchOptions) error {
	watchCtx, cancel := context.WithTimeout(ctx, time.Duration(opts.timeoutSec)*time.Second)
	defer cancel()

	cursor := opts.sinceSeq
	emitHit := func(ev watchEvent, status string) error {
		groupID := strings.TrimSpace(ev.GroupID)
		if groupID == "" {
			groupID = opts.groupID
		}
		return printJSONLine(e.stdout, watchHit{
			OK:        true,
			GroupID:   groupID,
			TaskID:    strings.TrimSpace(ev.TaskID),
			EventType: strings.TrimSpace(ev.EventType),
			Status:    status,
			Seq:       ev.Seq,
		})
	}
	emitTimeout := func() error {
		_ = printJSONLine(e.stdout, map[string]any{
			"ok":          false,
			"group_id":    opts.groupID,
			"status":      "timeout",
			"since_seq":   opts.sinceSeq,
			"timeout_sec": opts.timeoutSec,
			"reason":      "no target event within the configured timeout",
		})
		return &exitError{code: watchExitTimeout, printed: true}
	}
	emitUnreachable := func(detail string) error {
		if strings.TrimSpace(detail) == "" {
			detail = "maesgate hub is unreachable"
		}
		_ = printJSONLine(e.stdout, map[string]any{
			"ok":        false,
			"group_id":  opts.groupID,
			"status":    "server_unreachable",
			"since_seq": opts.sinceSeq,
			"reason":    detail,
		})
		return &exitError{code: watchExitUnreachable, printed: true}
	}

	// 1. Anti-race preflight against /api/v1/events/history.
	var historyEvents []watchEvent
	for attempt := 0; attempt < defaultWatchMaxRetries; attempt++ {
		events, err := e.fetchGroupHistory(ctx, watchCtx, target, opts.groupID, cursor)
		if err == nil {
			historyEvents = events
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var protoErr *watchProtocolError
		if errors.As(err, &protoErr) {
			return protoErr
		}
		var unreachErr *watchUnreachableError
		if errors.As(err, &unreachErr) {
			if attempt+1 >= defaultWatchMaxRetries {
				return emitUnreachable(unreachErr.Error())
			}
			delay := defaultWatchRetryDelay << attempt
			if !watchSleep(watchCtx, delay) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return emitUnreachable(unreachErr.Error())
			}
			continue
		}
		if watchCtx.Err() != nil {
			return emitTimeout()
		}
		return err
	}

	for _, ev := range historyEvents {
		if ev.Seq <= cursor {
			continue
		}
		cursor = ev.Seq
		status, ok := normalizeWatchEventStatus(ev.EventType)
		if !ok {
			continue
		}
		if err := emitHit(ev, status); err != nil {
			return err
		}
		if opts.once {
			return nil
		}
	}

	// 2. Subscribe to /api/v1/events/group SSE until a target event hits or timeout.
	failures := 0
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if watchCtx.Err() != nil {
			return emitTimeout()
		}
		connStart := time.Now()
		err := e.consumeGroupSSE(ctx, watchCtx, target, opts.groupID, &cursor, func(ev watchEvent, status string) (bool, error) {
			if err := emitHit(ev, status); err != nil {
				return false, err
			}
			return opts.once, nil
		})
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || watchCtx.Err() != nil {
			return emitTimeout()
		}
		var protoErr *watchProtocolError
		if errors.As(err, &protoErr) {
			return protoErr
		}
		var unreachErr *watchUnreachableError
		if errors.As(err, &unreachErr) {
			if time.Since(connStart) >= 5*time.Second {
				failures = 0
			}
			failures++
			if failures >= defaultWatchMaxRetries {
				return emitUnreachable(unreachErr.Error())
			}
			delay := defaultWatchRetryDelay << (failures - 1)
			if !watchSleep(watchCtx, delay) {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return emitTimeout()
			}
			continue
		}
		return err
	}
}

func (e *env) fetchGroupHistory(parentCtx, watchCtx context.Context, target *hubTarget, groupID string, sinceSeq int64) ([]watchEvent, error) {
	reqCtx, cancel := context.WithTimeout(watchCtx, watchHistoryReqTimeout)
	defer cancel()

	query := url.Values{}
	query.Set("group_id", groupID)
	query.Set("since_seq", strconv.FormatInt(sinceSeq, 10))
	endpoint := strings.TrimRight(target.Hub.URL, "/") + "/api/v1/events/history?" + query.Encode()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &watchProtocolError{err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(target.Credential.Token))

	resp, err := e.client.Do(req)
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, parentCtx.Err()
		}
		return nil, &watchUnreachableError{err: err}
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		if parentCtx.Err() != nil {
			return nil, parentCtx.Err()
		}
		return nil, &watchUnreachableError{err: err}
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/events/history: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode >= 500 {
		return nil, &watchUnreachableError{err: fmt.Errorf("GET /api/v1/events/history: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/events/history: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}
	var payload struct {
		Events []watchEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/events/history returned invalid JSON: %w", err)}
	}
	return payload.Events, nil
}

func (e *env) consumeGroupSSE(
	parentCtx, watchCtx context.Context,
	target *hubTarget,
	groupID string,
	cursor *int64,
	onHit func(ev watchEvent, status string) (stop bool, err error),
) error {
	query := url.Values{}
	query.Set("group_id", groupID)
	query.Set("since_seq", strconv.FormatInt(*cursor, 10))
	endpoint := strings.TrimRight(target.Hub.URL, "/") + "/api/v1/events/group?" + query.Encode()

	req, err := http.NewRequestWithContext(watchCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return &watchProtocolError{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(target.Credential.Token))
	req.Header.Set("Accept", sseHeader)
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := e.client.Do(req)
	if err != nil {
		if parentCtx.Err() != nil {
			return parentCtx.Err()
		}
		if watchCtx.Err() != nil {
			return watchCtx.Err()
		}
		return &watchUnreachableError{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &watchProtocolError{err: fmt.Errorf("GET /api/v1/events/group: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode >= 500 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &watchUnreachableError{err: fmt.Errorf("GET /api/v1/events/group: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &watchProtocolError{err: fmt.Errorf("GET /api/v1/events/group: HTTP %d: %s", resp.StatusCode, errorDetail(raw))}
	}

	dispatchFrame := func(eventName string, dataLines []string) (bool, error) {
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		if raw == "" || raw == "[DONE]" {
			return false, nil
		}
		var ev watchEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return false, nil
		}
		if strings.TrimSpace(ev.EventType) == "" && strings.TrimSpace(eventName) != "" {
			ev.EventType = strings.TrimSpace(eventName)
		}
		if ev.Seq <= *cursor {
			return false, nil
		}
		*cursor = ev.Seq
		status, ok := normalizeWatchEventStatus(ev.EventType)
		if !ok {
			return false, nil
		}
		return onHit(ev, status)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var eventName string
	var dataLines []string
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				stop, err := dispatchFrame(eventName, dataLines)
				eventName = ""
				dataLines = dataLines[:0]
				if err != nil {
					return err
				}
				if stop {
					return nil
				}
			} else {
				eventName = ""
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	if len(dataLines) > 0 {
		stop, err := dispatchFrame(eventName, dataLines)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	if watchCtx.Err() != nil {
		return watchCtx.Err()
	}
	if err := scanner.Err(); err != nil {
		return &watchUnreachableError{err: err}
	}
	return &watchUnreachableError{err: errors.New("event stream closed before target event")}
}

func watchSleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
