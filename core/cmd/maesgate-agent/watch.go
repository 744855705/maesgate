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

	defaultWatchRetryDelay = 100 * time.Millisecond
	// watchDefaultReconnectGraceSec is the silent exponential-backoff reconnect
	// grace period before watch returns exit code 125.
	watchDefaultReconnectGraceSec = 300
	// watchMaxCoalesceSec is the upper bound of the --coalesce window.
	watchMaxCoalesceSec = 30
	// watchCoalesceMaxBytes is the hard byte limit of the aggregated review bundle.
	watchCoalesceMaxBytes = 32 * 1024
	// watchV3RequestTimeout bounds each non-SSE history request.
	watchV3RequestTimeout = 10 * time.Second
	// watchV3MaxBackoff caps the exponential reconnect backoff.
	watchV3MaxBackoff = 5 * time.Second
)

// architectWatchV3EventStatuses is the exact set of 9 semantic wakeup events
// (docs/ARCHITECTURE.md §6.3). workspace_preflight_failed and every transient
// or internal event are deliberately absent and must never wake the architect.
var architectWatchV3EventStatuses = map[string]string{
	"plan_batch_ready":       "plan_batch_ready",
	"wave_ready_for_review":  "wave_ready_for_review",
	"architect_task_ready":   "architect_task_ready",
	"stage_verifying_ready":  "stage_verifying_ready",
	"stage_verify_escalated": "stage_verify_escalated",
	"wave_exception":         "wave_exception",
	"wave_merge_escalated":   "wave_merge_escalated",
	"executor_question":      "executor_question",
	"task_failed_escalated":  "task_failed_escalated",
}

type watchOptions struct {
	groupID           string
	once              bool
	sinceSeq          int64
	timeoutSec        int // 0 means calm unlimited wait per docs/ARCHITECTURE.md §6.3
	reconnectGraceSec int
	coalesceSec       int
}

type watchEvent struct {
	Seq         int64  `json:"seq"`
	GroupSeq    int64  `json:"group_seq,omitempty"`
	GroupID     string `json:"group_id"`
	TaskID      string `json:"task_id"`
	EventType   string `json:"event_type"`
	Status      string `json:"status"`
	PayloadJSON string `json:"payload_json,omitempty"`
}

func (ev watchEvent) effectiveSeq() int64 {
	if ev.Seq > 0 {
		return ev.Seq
	}
	return ev.GroupSeq
}

func normalizeWatchV3EventStatus(eventType string) (string, bool) {
	status, ok := architectWatchV3EventStatuses[strings.TrimSpace(eventType)]
	return status, ok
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

func cmdTaskWatch(ctx context.Context, e *env, args []string) error {
	fs := newCommand("task watch")
	group := fs.String("group", "", "任务组 ID")
	once := fs.Bool("once", true, "单次等待模式，命中目标事件后输出并退出")
	hub := fs.String("hub", "", "Hub 别名")
	agent := fs.String("agent", "", "架构师身份 ID")
	sinceSeq := fs.Int64("since-seq", 0, "起始事件序号")
	timeout := fs.Int("timeout", 0, "可选：等待超时秒数（默认 0 无限安静等待，仅显式传入正数时启用超时）")
	_ = fs.Bool("v3", true, "持久事件流与 9 类语义唤醒事件（始终启用）")
	reconnectGrace := fs.Int("reconnect-grace", watchDefaultReconnectGraceSec, "持续断连宽限秒数（超宽限退出码 125）")
	coalesce := fs.Int("coalesce", 0, "语义事件聚合窗口秒数（0 单事件模式，范围 0 或 1..30）")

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
	if *timeout < 0 {
		return fmt.Errorf("--timeout must be a non-negative integer")
	}
	if *coalesce < 0 || *coalesce > watchMaxCoalesceSec {
		return fmt.Errorf("--coalesce must be within 0..%d seconds", watchMaxCoalesceSec)
	}
	if *reconnectGrace < 0 {
		return fmt.Errorf("--reconnect-grace must be a non-negative integer")
	}

	target, err := e.resolveTarget(strings.TrimSpace(*hub), strings.TrimSpace(*agent), true)
	if err != nil {
		return err
	}
	if target.Agent.Role != agentcli.RoleArchitect {
		return fmt.Errorf("task watch requires architect role, got %q", target.Agent.Role)
	}

	return e.watchV3Group(ctx, target, watchOptions{
		groupID:           strings.TrimSpace(*group),
		once:              *once,
		sinceSeq:          *sinceSeq,
		timeoutSec:        *timeout,
		reconnectGraceSec: *reconnectGrace,
		coalesceSec:       *coalesce,
	})
}

func watchSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// watchV3Hit is the JSON line emitted when semantic wakeup events arrive.
type watchV3Hit struct {
	OK           bool                    `json:"ok"`
	GroupID      string                  `json:"group_id"`
	TaskID       string                  `json:"task_id,omitempty"`
	EventType    string                  `json:"event_type,omitempty"`
	Status       string                  `json:"status,omitempty"`
	Seq          int64                   `json:"seq"`
	Wakeup       bool                    `json:"wakeup,omitempty"`
	Count        int                     `json:"count,omitempty"`
	Events       []mechanicalBundleEvent `json:"events,omitempty"`
	ReviewBundle *mechanicalReviewBundle `json:"review_bundle,omitempty"`
}

func (e *env) watchV3Group(ctx context.Context, target *hubTarget, opts watchOptions) error {
	watchCtx := ctx
	var cancel context.CancelFunc
	if opts.timeoutSec > 0 {
		watchCtx, cancel = context.WithTimeout(ctx, time.Duration(opts.timeoutSec)*time.Second)
	} else {
		watchCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	grace := time.Duration(opts.reconnectGraceSec) * time.Second
	coalesce := time.Duration(opts.coalesceSec) * time.Second

	cursor := opts.sinceSeq
	pending := make([]watchEvent, 0, 16)
	var windowDeadline time.Time
	disconnectSince := time.Time{}
	backoff := defaultWatchRetryDelay

	emitIdle := func(reason string) error {
		_ = printJSONLine(e.stdout, map[string]any{
			"ok":          false,
			"group_id":    opts.groupID,
			"status":      "timeout",
			"wakeup":      false,
			"since_seq":   opts.sinceSeq,
			"last_seq":    cursor,
			"timeout_sec": opts.timeoutSec,
			"reason":      reason,
		})
		return nil
	}
	emitUnreachable := func(detail string) error {
		if strings.TrimSpace(detail) == "" {
			detail = "maesgate hub is unreachable"
		}
		_ = printJSONLine(e.stdout, map[string]any{
			"ok":        false,
			"group_id":  opts.groupID,
			"status":    "server_unreachable",
			"wakeup":    false,
			"since_seq": cursor,
			"reason":    detail,
		})
		return &exitError{code: watchExitUnreachable, printed: true}
	}
	emitProtocol := func(err error) error {
		_ = printJSONLine(e.stdout, map[string]any{
			"ok":        false,
			"group_id":  opts.groupID,
			"status":    "protocol_error",
			"wakeup":    false,
			"since_seq": cursor,
			"reason":    err.Error(),
		})
		return &exitError{code: 1, err: err}
	}

	collectIngest := func(events []watchEvent, now time.Time) int64 {
		added := int64(0)
		for _, ev := range events {
			seq := ev.effectiveSeq()
			if seq <= cursor {
				continue
			}
			cursor = seq
			status, ok := normalizeWatchV3EventStatus(ev.EventType)
			if !ok {
				continue
			}
			if coalesce > 0 && len(pending) == 0 {
				windowDeadline = now.Add(coalesce)
			}
			ev.Status = status
			if ev.GroupID == "" {
				ev.GroupID = opts.groupID
			}
			pending = append(pending, ev)
			added++
		}
		return added
	}

	emitPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		if opts.coalesceSec <= 0 {
			ev := pending[0]
			return printJSONLine(e.stdout, watchV3Hit{
				OK:        true,
				GroupID:   firstNonEmptyString(ev.GroupID, opts.groupID),
				TaskID:    strings.TrimSpace(ev.TaskID),
				EventType: strings.TrimSpace(ev.EventType),
				Status:    ev.Status,
				Seq:       ev.effectiveSeq(),
				Wakeup:    true,
			})
		}
		bundle := &mechanicalReviewBundle{
			GroupID: opts.groupID,
			Kind:    "watch",
			ID:      opts.groupID,
			Summary: fmt.Sprintf("%d semantic wakeup event(s) within %ds coalesce window", len(pending), opts.coalesceSec),
		}
		bundleEvents := make([]mechanicalBundleEvent, 0, len(pending))
		lastSeq := int64(0)
		for _, ev := range pending {
			seq := ev.effectiveSeq()
			if seq > lastSeq {
				lastSeq = seq
			}
			payload := strings.TrimSpace(ev.PayloadJSON)
			bundleEvents = append(bundleEvents, mechanicalBundleEvent{
				Seq:       seq,
				TaskID:    strings.TrimSpace(ev.TaskID),
				EventType: strings.TrimSpace(ev.EventType),
				Status:    ev.Status,
				Payload:   tailText(payload, 512),
			})
			if payload != "" {
				bundle.addPayload(ev.EventType, payload)
			}
		}
		bundle.Events = bundleEvents
		bundle.finalize(watchCoalesceMaxBytes)
		return printJSONLine(e.stdout, watchV3Hit{
			OK:           true,
			GroupID:      opts.groupID,
			Status:       "coalesced",
			Seq:          lastSeq,
			Wakeup:       true,
			Count:        len(pending),
			Events:       bundleEvents,
			ReviewBundle: bundle,
		})
	}

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if watchCtx.Err() != nil {
			if len(pending) > 0 {
				return emitPending()
			}
			return emitIdle("no semantic wakeup event within the configured timeout")
		}
		now := time.Now()
		if len(pending) > 0 && !windowDeadline.IsZero() && !now.Before(windowDeadline) {
			return emitPending()
		}

		// 1. Anti-race preflight / catch-up against the persistent group event log.
		events, err := e.fetchV3GroupEvents(ctx, watchCtx, target, opts.groupID, cursor)
		if err == nil {
			disconnectSince = time.Time{}
			backoff = defaultWatchRetryDelay
			collectIngest(events, time.Now())
			if len(pending) > 0 && (opts.coalesceSec <= 0 || !time.Now().Before(windowDeadline)) {
				return emitPending()
			}
			if len(pending) > 0 {
				remaining := time.Until(windowDeadline)
				if remaining > 0 {
					wait := remaining
					if wait > time.Second {
						wait = time.Second
					}
					if !watchSleep(watchCtx, wait) {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						return emitPending()
					}
				}
				continue
			}
			// 2. Subscribe to the push-based v3 SSE stream until an event arrives.
			streamErr := e.consumeV3GroupSSE(ctx, watchCtx, target, opts.groupID, &cursor, func(ev watchEvent) error {
				ev.GroupID = firstNonEmptyString(ev.GroupID, opts.groupID)
				collectIngest([]watchEvent{ev}, time.Now())
				if len(pending) > 0 && (opts.coalesceSec <= 0 || !time.Now().Before(windowDeadline)) {
					return errV3WatchEmit
				}
				return nil
			})
			if errors.Is(streamErr, errV3WatchEmit) {
				return emitPending()
			}
			if streamErr == nil {
				continue
			}
			var protoErr *watchProtocolError
			if errors.As(streamErr, &protoErr) {
				return emitProtocol(protoErr.err)
			}
			err = streamErr
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if watchCtx.Err() != nil {
			if len(pending) > 0 {
				return emitPending()
			}
			return emitIdle("no semantic wakeup event within the configured timeout")
		}
		var protoErr *watchProtocolError
		if errors.As(err, &protoErr) {
			return emitProtocol(protoErr.err)
		}
		if disconnectSince.IsZero() {
			disconnectSince = time.Now()
		}
		if grace <= 0 || time.Since(disconnectSince) >= grace {
			return emitUnreachable(err.Error())
		}
		if len(pending) > 0 && !windowDeadline.IsZero() && !time.Now().Before(windowDeadline) {
			return emitPending()
		}
		if len(pending) > 0 && !windowDeadline.IsZero() && time.Until(windowDeadline) < backoff {
			backoff = time.Until(windowDeadline)
		}
		if !watchSleep(watchCtx, backoff) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if len(pending) > 0 {
				return emitPending()
			}
			return emitIdle("no semantic wakeup event within the configured timeout")
		}
		backoff *= 2
		if backoff > watchV3MaxBackoff {
			backoff = watchV3MaxBackoff
		}
	}
}

var errV3WatchEmit = errors.New("watch: emit coalesced v3 events")

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// fetchV3GroupEvents reads the persistent v3 group event log since cursor.
func (e *env) fetchV3GroupEvents(parentCtx, watchCtx context.Context, target *hubTarget, groupID string, sinceSeq int64) ([]watchEvent, error) {
	reqCtx, cancel := context.WithTimeout(watchCtx, watchV3RequestTimeout)
	defer cancel()
	query := url.Values{}
	query.Set("since_seq", strconv.FormatInt(sinceSeq, 10))
	endpoint := strings.TrimRight(target.Hub.URL, "/") + "/api/v1/v3/groups/" + url.PathEscape(groupID) + "/events?" + query.Encode()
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
		if watchCtx.Err() != nil {
			return nil, watchCtx.Err()
		}
		return nil, &watchUnreachableError{err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		if watchCtx.Err() != nil {
			return nil, watchCtx.Err()
		}
		return nil, &watchUnreachableError{err: err}
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events: HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode >= 500 {
		return nil, &watchUnreachableError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events: HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events: HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	var payload struct {
		Events []watchEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &watchProtocolError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events returned invalid JSON: %w", groupID, err)}
	}
	return payload.Events, nil
}

// consumeV3GroupSSE streams the push-based v3 SSE endpoint with keepalives
// (no artificial 10s server disconnect).
func (e *env) consumeV3GroupSSE(
	parentCtx, watchCtx context.Context,
	target *hubTarget,
	groupID string,
	cursor *int64,
	onEvent func(ev watchEvent) error,
) error {
	query := url.Values{}
	query.Set("since_seq", strconv.FormatInt(*cursor, 10))
	query.Set("stream", "1")
	endpoint := strings.TrimRight(target.Hub.URL, "/") + "/api/v1/v3/groups/" + url.PathEscape(groupID) + "/events?" + query.Encode()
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
		return &watchProtocolError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events (SSE): HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode >= 500 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &watchUnreachableError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events (SSE): HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &watchProtocolError{err: fmt.Errorf("GET /api/v1/v3/groups/%s/events (SSE): HTTP %d: %s", groupID, resp.StatusCode, errorDetail(raw))}
	}
	dispatch := func(dataLines []string) error {
		raw := strings.TrimSpace(strings.Join(dataLines, "\n"))
		if raw == "" || raw == "[DONE]" {
			return nil
		}
		var ev watchEvent
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			return nil
		}
		seq := ev.effectiveSeq()
		if seq <= *cursor {
			return nil
		}
		if _, ok := normalizeWatchV3EventStatus(ev.EventType); !ok {
			*cursor = seq
			return nil
		}
		return onEvent(ev)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataLines []string
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if len(dataLines) > 0 {
				if err := dispatch(dataLines); err != nil {
					return err
				}
				dataLines = dataLines[:0]
			}
			continue
		}
		if strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			dataLines = append(dataLines, val)
		}
	}
	if len(dataLines) > 0 {
		if err := dispatch(dataLines); err != nil {
			return err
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
	return nil
}
