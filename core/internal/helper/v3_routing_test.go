package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/744855705/maesgate/core/internal/model"
)

// v3GroupRouteModelFixture 在测试夹具上注册组默认执行器（含两个可选模型）。
func v3GroupRouteSetupExecutor(fx *brokerFixture) {
	fx.execs.put(model.ExecutorRecord{
		ExecutorID:   "grp-exec",
		DisplayName:  "Group Executor",
		Kind:         "dsh",
		Status:       model.ExecutorStatusOnline,
		Capabilities: model.ExecutorCapabilities{Helper: true},
		Models: []model.ExecutorModelInfo{
			{ID: "grp-model", Provider: "grp-provider", DisplayName: "Group Model", ReasoningEfforts: []string{"low", "high"}},
			{ID: "override-model", Provider: "override-provider", DisplayName: "Override Model", ReasoningEfforts: []string{"low", "medium", "high"}},
		},
	})
}

func v3GroupRouteLookup(calls *atomic.Int32) GroupRouteLookup {
	return GroupRouteLookupFunc(func(_ context.Context, groupID string) (*GroupRoute, error) {
		if calls != nil {
			calls.Add(1)
		}
		if groupID != "G-V3-1" {
			return nil, fmt.Errorf("group %s not found", groupID)
		}
		return &GroupRoute{
			DefaultExecutor:        "grp-exec",
			DefaultModel:           "grp-model",
			DefaultModelProvider:   "grp-provider",
			DefaultReasoningEffort: "high",
		}, nil
	})
}

// v3RunGroupHelperSync 执行一次带自动响应器的 Helper 调用并返回 SSE 载荷与原始 JSON。
func v3RunGroupHelperSync(t *testing.T, fx *brokerFixture, req model.HelperRunRequest) (*model.HelperRunResponse, model.HelperRequestPayload, map[string]any) {
	t.Helper()
	type capturedFrame struct {
		payload model.HelperRequestPayload
		raw     map[string]any
	}
	capturedCh := make(chan capturedFrame, 1)
	doneCh := make(chan error, 1)
	fx.disp.setOnRequest(func(executorID string, payload []byte) {
		var typed model.HelperRequestPayload
		var raw map[string]any
		if err := json.Unmarshal(payload, &typed); err != nil {
			doneCh <- err
			return
		}
		if err := json.Unmarshal(payload, &raw); err != nil {
			doneCh <- err
			return
		}
		capturedCh <- capturedFrame{payload: typed, raw: raw}
		go func() {
			if _, err := fx.broker.Claim(context.Background(), typed.RunID, "inst-v3", executorID); err != nil {
				doneCh <- err
				return
			}
			cb := model.HelperCallbackPayload{
				Status:        model.HelperStatusOk,
				Answer:        "ok",
				Transcript:    []model.HelperTranscriptEvent{},
				AccessedFiles: []model.HelperAccessedFile{},
				Commands:      []model.HelperCommandRecord{},
				RawArtifacts:  []model.HelperRawArtifact{},
			}
			if _, err := fx.broker.Complete(context.Background(), typed.RunID, executorID, cb); err != nil {
				doneCh <- err
				return
			}
			doneCh <- nil
		}()
	})
	resp, err := fx.broker.Run(context.Background(), "arch", req)
	if err != nil {
		fx.disp.setOnRequest(nil)
		t.Fatalf("helper Run failed: %v", err)
	}
	select {
	case ferr := <-doneCh:
		if ferr != nil {
			fx.disp.setOnRequest(nil)
			t.Fatalf("auto responder failed: %v", ferr)
		}
	default:
		waitErr(t, doneCh, "auto responder")
	}
	frame := <-capturedCh
	fx.disp.setOnRequest(nil)
	return resp, frame.payload, frame.raw
}

func TestV3PreGroupHelperNeverInheritsGroupOrSavedRoute(t *testing.T) {
	var calls atomic.Int32
	fx := newBrokerFixture(t, func(o *Options) {
		o.GroupRouteLookup = v3GroupRouteLookup(&calls)
	})
	v3GroupRouteSetupExecutor(fx)
	// 即便曾配置过持久化路由，建组前无 GroupID 的请求也绝不使用。
	configureTestHelperRoute(t, fx)

	for _, tc := range []model.HelperRunRequest{
		{Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo},
		{Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo, ExecutorID: "grp-exec"},
		{Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo, ExecutorID: "grp-exec", ModelID: "grp-model"},
	} {
		_, err := fx.broker.Run(context.Background(), "arch", tc)
		requireHelperError(t, err, model.HelperErrNotConfigured)
	}
	if calls.Load() != 0 {
		t.Fatalf("GroupRouteLookup must not be consulted for pre-group requests, got %d calls", calls.Load())
	}
}

func TestV3GroupHelperInheritsRouteAndForcesReadonly(t *testing.T) {
	var calls atomic.Int32
	fx := newBrokerFixture(t, func(o *Options) {
		o.GroupRouteLookup = v3GroupRouteLookup(&calls)
	})
	v3GroupRouteSetupExecutor(fx)
	ctx := context.Background()

	cases := []struct {
		name  string
		kind  string
		repro *bool
	}{
		{"helper_review second stage", model.HelperKindReview, nil},
		{"helper_test overridden to readonly", model.HelperKindTest, nil},
		{"helper_inspect", model.HelperKindInspect, nil},
		{"helper_triage with allow_repro still readonly", model.HelperKindTriage, boolPtrV3Routing(true)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, sse, raw := v3RunGroupHelperSync(t, fx, model.HelperRunRequest{
				GroupID:    "G-V3-1",
				Kind:       tc.kind,
				Prompt:     "review stage diff",
				RepoPath:   fx.repo,
				AllowRepro: tc.repro,
			})
			if resp.ExecMode != model.HelperExecModeReadonly {
				t.Fatalf("resp ExecMode = %q, want readonly", resp.ExecMode)
			}
			if sse.ExecMode != model.HelperExecModeReadonly {
				t.Fatalf("SSE exec_mode = %q, want readonly", sse.ExecMode)
			}
			if sse.ExecutorID != "grp-exec" || sse.ModelID != "grp-model" || sse.Provider != "grp-provider" || sse.ReasoningEffort != "high" {
				t.Fatalf("inherited route mismatch: %+v", sse)
			}
			if !strings.Contains(sse.Prompt, `"exec_mode":"readonly"`) {
				t.Fatalf("prompt params must lock readonly mode, got: %s", sse.Prompt)
			}
			rec, err := fx.broker.GetRun(ctx, resp.RunID)
			if err != nil {
				t.Fatalf("GetRun: %v", err)
			}
			if rec.ExecMode != model.HelperExecModeReadonly || rec.GroupID != "G-V3-1" || rec.ModelID != "grp-model" {
				t.Fatalf("persisted run record mismatch: %+v", rec)
			}
			// 载荷中绝不携带 push 凭据/令牌/写授权字段。
			for _, key := range []string{"push_token", "push_grant", "push_credential", "node_token", "token", "approval_id", "write_token"} {
				if _, ok := raw[key]; ok {
					t.Fatalf("readonly helper payload must not contain %q", key)
				}
			}
		})
	}
	if int(calls.Load()) < len(cases) {
		t.Fatalf("expected group route lookup calls, got %d", calls.Load())
	}
}

func TestV3GroupHelperExplicitOverrideWinsAndPartialOverride(t *testing.T) {
	fx := newBrokerFixture(t, nil) // 先不注入 GroupRouteLookup，测试纯显式组内路由
	v3GroupRouteSetupExecutor(fx)

	// 无 lookup 时显式组内路由仍可用，但强制只读。
	resp, sse, _ := v3RunGroupHelperSync(t, fx, model.HelperRunRequest{
		GroupID:         "G-V3-1",
		ExecutorID:      "grp-exec",
		ModelID:         "override-model",
		Provider:        "override-provider",
		ReasoningEffort: "medium",
		Kind:            model.HelperKindTest,
		Prompt:          "run test explicitly",
		RepoPath:        fx.repo,
	})
	if resp.ExecMode != model.HelperExecModeReadonly || sse.ExecMode != model.HelperExecModeReadonly {
		t.Fatalf("explicit group helper must still be readonly: resp=%q sse=%q", resp.ExecMode, sse.ExecMode)
	}
	if sse.ModelID != "override-model" || sse.ReasoningEffort != "medium" {
		t.Fatalf("explicit override ignored: %+v", sse)
	}

	// 无 lookup 且未给全显式参数 → 拒绝并返回候选。
	_, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		GroupID: "G-V3-1", Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo,
	})
	requireHelperError(t, err, model.HelperErrNotConfigured)

	// 注入 lookup 后，部分显式覆盖保留、缺失字段继承大组默认。
	fx.broker.SetGroupRouteLookup(v3GroupRouteLookup(nil))
	_, sse, _ = v3RunGroupHelperSync(t, fx, model.HelperRunRequest{
		GroupID:  "G-V3-1",
		ModelID:  "override-model",
		Provider: "override-provider",
		Kind:     model.HelperKindInspect,
		Prompt:   "partial override",
		RepoPath: fx.repo,
	})
	if sse.ModelID != "override-model" || sse.Provider != "override-provider" || sse.ExecutorID != "grp-exec" || sse.ReasoningEffort != "high" {
		t.Fatalf("partial override merge mismatch: %+v", sse)
	}
}

func TestV3GroupHelperLookupErrorAndIncompleteGroupRoute(t *testing.T) {
	fx := newBrokerFixture(t, nil)
	v3GroupRouteSetupExecutor(fx)
	fx.broker.SetGroupRouteLookup(GroupRouteLookupFunc(func(_ context.Context, _ string) (*GroupRoute, error) {
		return nil, errors.New("db unavailable")
	}))
	_, err := fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		GroupID: "G-V3-1", Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo,
	})
	requireHelperError(t, err, model.HelperErrNotConfigured)

	// 大组本身缺省推理强度且调用方未补 → 拒绝下发，绝不偷用全局默认。
	fx.broker.SetGroupRouteLookup(GroupRouteLookupFunc(func(_ context.Context, _ string) (*GroupRoute, error) {
		return &GroupRoute{DefaultExecutor: "grp-exec", DefaultModel: "grp-model"}, nil
	}))
	_, err = fx.broker.Run(context.Background(), "arch", model.HelperRunRequest{
		GroupID: "G-V3-1", Kind: model.HelperKindInspect, Prompt: "p", RepoPath: fx.repo,
	})
	requireHelperError(t, err, model.HelperErrNotConfigured)
}

func boolPtrV3Routing(b bool) *bool { return &b }
