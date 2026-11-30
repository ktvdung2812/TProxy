package router

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/tproxy/tproxy/internal/canonical"
	"github.com/tproxy/tproxy/internal/providers"
	"github.com/tproxy/tproxy/internal/security"
	"github.com/tproxy/tproxy/internal/store"
)

func TestWrapEventsRecordsCanceledStreamUsage(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	input := make(chan canonical.Event, 17)
	for index := 0; index < cap(input); index++ {
		input <- canonical.Event{Type: canonical.EventTextDelta, Text: "chunk"}
	}
	close(input)
	output := requestRouter.wrapEvents(ctx, workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "canceled-stream"}, time.Now(), input, nil)
	deadline := time.Now().Add(time.Second)
	for len(output) < cap(output) && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	if len(output) != cap(output) {
		t.Fatalf("wrapped stream buffer=%d want %d", len(output), cap(output))
	}
	cancel()
	for range output {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 499 {
		t.Fatalf("canceled stream usage=%+v", usage)
	}
	if usage[0].ErrorCode != "client_canceled" {
		t.Fatalf("canceled stream error code=%q", usage[0].ErrorCode)
	}
}

func TestWrapEventsPersistsClusterBorrower(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{Type: canonical.EventMessageEnd}
	close(input)
	request := canonical.Request{RequestID: "cluster-stream", Metadata: map[string]any{"cluster_borrower": "key:shared"}}
	for range requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), request, time.Now(), input, nil) {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil || len(usage) != 1 || usage[0].ClusterBorrower != "key:shared" {
		t.Fatalf("stream usage = %+v, %v", usage, err)
	}
}

func TestWrapEventsMarksEOFWithoutTerminalEventAsFailure(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{Type: canonical.EventTextDelta, Text: "partial"}
	close(input)
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "incomplete-stream"}, time.Now(), input, nil)
	foundError := false
	for event := range output {
		if event.Type == canonical.EventError {
			foundError = true
		}
	}
	if !foundError {
		t.Fatal("incomplete stream closed without an error event")
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 502 {
		t.Fatalf("incomplete stream usage=%+v", usage)
	}
	if usage[0].ErrorCode != "upstream_stream_incomplete" {
		t.Fatalf("incomplete stream error code=%q", usage[0].ErrorCode)
	}
}

func TestWrapEventsMergesUsageChunks(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 4)
	input <- canonical.Event{Type: canonical.EventUsage, Usage: &canonical.Usage{InputTokens: 11, CachedTokens: 3}}
	input <- canonical.Event{Type: canonical.EventUsage, Usage: &canonical.Usage{OutputTokens: 7, ReasoningTokens: 2}}
	input <- canonical.Event{Type: canonical.EventMessageEnd}
	close(input)
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "merged-usage"}, time.Now(), input, nil)
	for range output {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].InputTokens != 11 || usage[0].OutputTokens != 7 || usage[0].ReasoningTokens != 2 {
		t.Fatalf("merged usage=%+v", usage)
	}
}

func TestWrapEventsRecordsPassthroughUsageBeforeCompleted(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 4)
	input <- canonical.Event{Type: canonical.EventUsage, Usage: &canonical.Usage{InputTokens: 120, OutputTokens: 40, CachedTokens: 80}}
	input <- canonical.Event{
		Type:     canonical.EventResponsesSSE,
		SSEEvent: "response.completed",
		SSEData:  []byte(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":120,"output_tokens":40,"input_tokens_details":{"cached_tokens":80}}}}`),
	}
	close(input)
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "passthrough-usage"}, time.Now(), input, nil)
	for range output {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].InputTokens != 120 || usage[0].OutputTokens != 40 || usage[0].CachedTokens != 80 {
		t.Fatalf("passthrough usage=%+v", usage)
	}
}

func TestWrapEventsFinalizesOnMessageEndWithoutWaitingForChannelClose(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{Type: canonical.EventMessageEnd}
	released := make(chan struct{})
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "terminal-open-channel"}, time.Now(), input, func() { close(released) })
	select {
	case event := <-output:
		if event.Type != canonical.EventMessageEnd {
			t.Fatalf("terminal event=%+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("message end was not forwarded")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("stream release waited for an open adapter channel")
	}
	close(input)
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 200 {
		t.Fatalf("terminal usage=%+v", usage)
	}
}

func TestWrapEventsFinalizesOnErrorWithoutWaitingForChannelClose(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{Type: canonical.EventError, Err: &providers.ProviderError{Status: 502, Code: "upstream_broken", Message: "broken"}}
	released := make(chan struct{})
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), workflowTestSelection(), canonical.Request{RequestID: "error-open-channel"}, time.Now(), input, func() { close(released) })
	select {
	case event := <-output:
		if event.Type != canonical.EventError || event.Err == nil || event.Err.Error() != "broken" {
			t.Fatalf("error event=%+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("error event was not forwarded")
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("error stream release waited for an open adapter channel")
	}
	close(input)
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 502 || usage[0].ErrorCode != "upstream_broken" {
		t.Fatalf("error usage=%+v", usage)
	}
}

func TestValidateStreamResultRejectsNilChannel(t *testing.T) {
	if err := validateStreamResult(nil, nil); providers.Code(err) != "provider_protocol_error" {
		t.Fatalf("nil stream validation error=%v code=%q", err, providers.Code(err))
	}
	events := make(chan canonical.Event)
	close(events)
	if err := validateStreamResult(events, nil); err != nil {
		t.Fatalf("valid stream rejected: %v", err)
	}
}

func workflowTestModel() store.PublicModel {
	return store.PublicModel{ID: "workflow-model"}
}

func workflowTestSelection() Selection {
	return Selection{
		Model:      workflowTestModel(),
		Route:      store.RouteTarget{UpstreamModel: "workflow-upstream"},
		Provider:   store.Provider{ID: "workflow-provider"},
		Credential: store.Credential{ID: "workflow-credential"},
		Attempt:    1,
	}
}

func workflowTestStore(t *testing.T) *store.Store {
	t.Helper()
	key, err := security.GenerateMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	encryptor, err := security.NewEncryptor(key)
	if err != nil {
		t.Fatal(err)
	}
	dataStore, err := store.OpenSQLite(filepath.Join(t.TempDir(), "workflow.db"), encryptor)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dataStore.Close() })
	return dataStore
}

func TestWrapEventsRestsAccountOnMidStreamModelCapacity(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 2)
	input <- canonical.Event{Type: canonical.EventTextDelta, Text: "partial"}
	input <- canonical.Event{Type: canonical.EventError, Err: &providers.ProviderError{Status: 429, Code: providers.CodeUpstreamModelAtCapacity, Message: "Selected model is at capacity. Please try a different model."}}
	close(input)
	selection := workflowTestSelection()
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), selection, canonical.Request{RequestID: "capacity-stream"}, time.Now(), input, nil)
	for range output {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 429 || usage[0].ErrorCode != providers.CodeUpstreamModelAtCapacity {
		t.Fatalf("capacity stream usage=%+v", usage)
	}
	// One account reporting capacity rests that account for the model; the
	// pair stays open for the provider's other accounts.
	assertCapacityRestedAccountOnly(t, dataStore, requestRouter, selection)
}

func TestWrapEventsRestsAccountOnPassthroughCapacityFailure(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{
		Type:     canonical.EventResponsesSSE,
		SSEEvent: "response.failed",
		SSEData:  []byte(`{"type":"response.failed","response":{"status":"failed","error":{"code":"model_at_capacity","message":"Selected model is at capacity. Please try a different model."}}}`),
	}
	close(input)
	selection := workflowTestSelection()
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), selection, canonical.Request{RequestID: "capacity-passthrough"}, time.Now(), input, nil)
	for range output {
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 429 || usage[0].ErrorCode != providers.CodeUpstreamModelAtCapacity {
		t.Fatalf("passthrough capacity usage=%+v", usage)
	}
	assertCapacityRestedAccountOnly(t, dataStore, requestRouter, selection)
}

func TestWrapEventsDoesNotBenchOnGenericMidStreamFailure(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	input := make(chan canonical.Event, 1)
	input <- canonical.Event{Type: canonical.EventError, Err: &providers.ProviderError{Status: 502, Code: "upstream_response_failed", Message: "boom"}}
	close(input)
	selection := workflowTestSelection()
	output := requestRouter.wrapEvents(context.Background(), workflowTestModel(), selection, canonical.Request{RequestID: "generic-failed-stream"}, time.Now(), input, nil)
	for range output {
	}
	until, err := dataStore.ModelCooldownUntil(context.Background(), selection.Credential.ID, selection.Route.UpstreamModel, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !until.IsZero() {
		t.Fatal("generic mid-stream failure should not bench the credential")
	}
}

// assertCapacityRestedAccountOnly checks the outcome of a single capacity
// report: the account that saw it sits out the model, the account itself is not
// flagged, and the provider/model pair stays open for other accounts.
func assertCapacityRestedAccountOnly(t *testing.T, dataStore *store.Store, requestRouter *Router, selection Selection) {
	t.Helper()
	until, err := dataStore.ModelCooldownUntil(context.Background(), selection.Credential.ID, selection.Route.UpstreamModel, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !until.After(time.Now()) {
		t.Fatal("account that reported the model at capacity was not rested for that model")
	}
	if _, benched := requestRouter.modelCapacityUntil(selection.Provider.ID, selection.Route.UpstreamModel, time.Now()); benched {
		t.Fatal("a single account's capacity report benched the whole provider/model pair")
	}
}

// Codex aborts the moment it reads an error frame, before the response.failed
// that follows it. That hang-up must not turn the upstream's capacity failure
// into a client cancellation, or no cooldown is ever applied and session
// affinity keeps sending the conversation back to the saturated account.
func TestWrapEventsKeepsCapacityFailureWhenClientHangsUpOnErrorFrame(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan canonical.Event, 2)
	input <- canonical.Event{Type: canonical.EventResponsesSSE, SSEEvent: "response.created", SSEData: []byte(`{"type":"response.created","response":{"id":"resp_1"}}`)}
	input <- canonical.Event{
		Type:     canonical.EventResponsesSSE,
		SSEEvent: "error",
		SSEData:  []byte(`{"type":"error","error":{"type":"service_unavailable_error","code":"server_is_overloaded","message":"Selected model is at capacity. Please try a different model."}}`),
	}
	// The upstream keeps the stream open: response.failed has not arrived yet.
	selection := workflowTestSelection()
	output := requestRouter.wrapEvents(ctx, workflowTestModel(), selection, canonical.Request{RequestID: "capacity-error-frame"}, time.Now(), input, nil)
	for event := range output {
		if event.SSEEvent == "error" {
			cancel()
		}
	}
	usage, err := dataStore.RecentUsage(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(usage) != 1 || usage[0].Status != 429 || usage[0].ErrorCode != providers.CodeUpstreamModelAtCapacity {
		t.Fatalf("capacity error-frame usage=%+v, want 429 %s", usage, providers.CodeUpstreamModelAtCapacity)
	}
	assertCapacityRestedAccountOnly(t, dataStore, requestRouter, selection)
}

func TestModelAtCapacityBenchesPairOnlyWhenAccountsAgree(t *testing.T) {
	dataStore := workflowTestStore(t)
	requestRouter := New(dataStore, providers.NewRegistry())
	ctx := context.Background()
	capacityErr := &providers.ProviderError{Status: 429, Code: providers.CodeUpstreamModelAtCapacity, Message: "Selected model is at capacity. Please try a different model."}
	pairBenched := func() bool {
		_, benched := requestRouter.modelCapacityUntil("codex", "gpt-model", time.Now())
		return benched
	}

	// The same account reporting twice is still one account's blip.
	requestRouter.setCredentialCooldown(ctx, "codex", "account-a", "gpt-model", capacityErr)
	requestRouter.setCredentialCooldown(ctx, "codex", "account-a", "gpt-model", capacityErr)
	if pairBenched() {
		t.Fatal("one account's repeated capacity reports benched the pair")
	}

	// A success on the pair means capacity is back: earlier reports no longer count.
	requestRouter.clearModelAtCapacity("codex", "gpt-model")
	requestRouter.setCredentialCooldown(ctx, "codex", "account-b", "gpt-model", capacityErr)
	if pairBenched() {
		t.Fatal("a report from before a success counted toward the escalation")
	}

	// A second, different account agreeing inside the window benches the pair.
	requestRouter.setCredentialCooldown(ctx, "codex", "account-c", "gpt-model", capacityErr)
	if !pairBenched() {
		t.Fatal("two accounts reporting the model at capacity did not bench the pair")
	}
	for _, account := range []string{"account-a", "account-b", "account-c"} {
		until, err := dataStore.ModelCooldownUntil(ctx, account, "gpt-model", time.Now())
		if err != nil || !until.After(time.Now()) {
			t.Fatalf("%s model cooldown = %v, %v; want active", account, until, err)
		}
	}
	if _, benched := requestRouter.modelCapacityUntil("codex", "other-model", time.Now()); benched {
		t.Fatal("capacity on one model benched a sibling model")
	}
}
