package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/744855705/maesgate/core/internal/model"
)

func TestGroupAndTaskArchiveSessions(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	taskID := h.createGroup("G-ARCH-1")
	h.startGroup("G-ARCH-1")

	// 1. 订阅目标执行器 dsh 的 launcher SSE，验证 archive_session 帧定向投递。
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, err := http.NewRequestWithContext(sseCtx, http.MethodGet, h.http.URL+"/api/v1/events/launcher?executor_id=dsh", nil)
	if err != nil {
		t.Fatalf("build launcher request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+h.execToken)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("connect launcher SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("launcher SSE status = %d, want 200", resp.StatusCode)
	}

	archiveFrames := make(chan map[string]any, 8)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		var eventName string
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "event:") {
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") && eventName == "archive_session" {
				raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				var parsed map[string]any
				if json.Unmarshal([]byte(raw), &parsed) == nil {
					archiveFrames <- parsed
				}
			} else if line == "" {
				eventName = ""
			}
		}
	}()

	// 2. 绑定子任务会话。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", h.execToken, map[string]any{
		"executor": "dsh", "session_id": "sess-task-arch-1",
	}, http.StatusOK)

	// 3. 查询任务组会话列表应返回 1 条活跃未归档会话
	listResp := h.mustDo(http.MethodGet, "/api/v1/groups/G-ARCH-1/sessions", h.archToken, nil, http.StatusOK)
	if got := int(listResp["total_count"].(float64)); got != 1 {
		t.Fatalf("total_count = %d, want 1 (%v)", got, listResp)
	}
	if got := int(listResp["archived_count"].(float64)); got != 0 {
		t.Fatalf("archived_count = %d, want 0", got)
	}

	// 执行器令牌无权归档（仅架构师/管理员可操作）
	code, _ := h.do(http.MethodPost, "/api/v1/groups/G-ARCH-1/archive-sessions", h.execToken, map[string]any{})
	if code != http.StatusForbidden {
		t.Fatalf("executor archive-sessions = %d, want 403", code)
	}

	// 4. 默认归档：跳过活跃子任务会话
	arch1 := h.mustDo(http.MethodPost, "/api/v1/groups/G-ARCH-1/archive-sessions", h.archToken, map[string]any{
		"reason": "清理已完成会话",
	}, http.StatusOK)
	if got := int(arch1["archived_count"].(float64)); got != 0 {
		t.Fatalf("first archive archived_count = %d, want 0 (%v)", got, arch1)
	}
	if got := int(arch1["skipped_active_count"].(float64)); got != 1 {
		t.Fatalf("first archive skipped_active_count = %d, want 1 (%v)", got, arch1)
	}

	// 活跃子任务单条归档（默认 include_active=false）返回 409
	code, body := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/archive-session", h.archToken, map[string]any{
		"session_id": "sess-task-arch-1",
	})
	errObj, _ := body["error"].(map[string]any)
	if code != http.StatusConflict || errObj["code"] != "task_session_active" {
		t.Fatalf("active task archive = %d %v, want 409 task_session_active", code, body)
	}

	// 5. 将子任务置为 done 后再次一键归档，验证子任务会话归档且 session_id 仍保留在数据库
	if _, err := h.server.store.DB().Exec(`UPDATE tasks SET status = ? WHERE task_id = ?`, string(model.StatusDone), taskID); err != nil {
		t.Fatalf("mark task done: %v", err)
	}
	arch2 := h.mustDo(http.MethodPost, "/api/v1/groups/G-ARCH-1/archive-sessions", h.archToken, map[string]any{
		"session_id": "sess-task-arch-1",
		"reason":     "任务组收口归档",
	}, http.StatusOK)
	if got := int(arch2["archived_count"].(float64)); got != 1 {
		t.Fatalf("second archive archived_count = %d, want 1 (%v)", got, arch2)
	}
	select {
	case frame := <-archiveFrames:
		if frame["session_id"] != "sess-task-arch-1" || frame["task_id"] != taskID {
			t.Fatalf("unexpected task archive frame: %v", frame)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for archive_session SSE frame for task")
	}

	// 数据库中的 tasks.session_id 必须保留，供后续按 session_id 查找
	afterTask, err := h.server.engine.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if afterTask.SessionID != "sess-task-arch-1" {
		t.Fatalf("task session_id was cleared or mutated: %q, want sess-task-arch-1", afterTask.SessionID)
	}
	finalList := h.mustDo(http.MethodGet, "/api/v1/groups/G-ARCH-1/sessions", h.archToken, nil, http.StatusOK)
	if got := int(finalList["archived_count"].(float64)); got != 1 {
		t.Fatalf("final archived_count = %d, want 1 (%v)", got, finalList)
	}
}
