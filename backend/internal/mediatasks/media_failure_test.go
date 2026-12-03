package mediatasks

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type settleCall struct {
	units       int64
	measurement string
}
type settleQuota struct {
	imageQuota
	mu    sync.Mutex
	calls []settleCall
}

func (q *settleQuota) Settle(_ context.Context, _ int64, _ string, _ string, units int64, measurement string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls = append(q.calls, settleCall{units, measurement})
	return nil
}
func (q *settleQuota) settled() []settleCall {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]settleCall(nil), q.calls...)
}

type audioRoutes struct{}

func (audioRoutes) Resolve(context.Context, Owner, string, string) (Provider, error) {
	return Provider{Kind: Audio, Key: "fixture"}, nil
}
func (audioRoutes) Reopen(context.Context, Owner, *Task) (Provider, error) {
	return Provider{Kind: Audio, Key: "fixture"}, nil
}

// runSpeech creates one audio task whose supplier answers with body (or fails the
// transport when body is empty) and returns the stored task once it left running.
func runSpeech(t *testing.T, body string) (*Task, *settleQuota, *imageTaskStore) {
	t.Helper()
	store, quota := &imageTaskStore{}, &settleQuota{}
	supplier := &OfficialSupplier{Client: fixtureClient(func(*http.Request) (*http.Response, error) {
		if body == "" {
			return nil, errors.New("connection reset")
		}
		return response(200, body), nil
	})}
	engine := NewEngine(store, quota, audioRoutes{}, supplier)
	owner := Owner{UserID: 1, APIKeyID: 2, GroupID: 3}
	created, err := engine.Create(context.Background(), owner, Audio, "request-1", Request{Model: SpeechModel, Input: "你好", Speed: 1})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		task, e := store.Get(context.Background(), owner, Audio, created.ID)
		if e == nil && task.Status != "queued" && task.Status != "running" {
			// settlement runs right after the save; give it the same window
			time.Sleep(20 * time.Millisecond)
			return task, quota, store
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("execution did not finish")
	return nil, nil, nil
}

func TestImmediateProviderErrorWithoutAudioFailsAndSettlesZero(t *testing.T) {
	body := "data: {\"code\":55000001,\"message\":\"speaker S_abc123456789 rejected, key sk_live_0123456789abcdef see https://example.com/x?token=1\"}\n"
	task, quota, _ := runSpeech(t, body)
	if task.Status != "failed" || task.Error == nil || task.Error.Code != "speech_provider_rejected" {
		t.Fatalf("not a definite failure: %+v", task)
	}
	if task.SettlementUnits == nil || *task.SettlementUnits != 0 {
		t.Fatalf("settlement not zero: %v", task.SettlementUnits)
	}
	calls := quota.settled()
	if len(calls) == 0 || calls[0].units != 0 {
		t.Fatalf("reservation not released: %v", calls)
	}
	if task.ProviderError == nil || task.ProviderError.Code != "55000001" {
		t.Fatalf("provider code not kept: %+v", task.ProviderError)
	}
	for _, leaked := range []string{"S_abc", "sk_live", "example.com", "0123456789abcdef"} {
		if strings.Contains(task.ProviderError.Message, leaked) {
			t.Fatalf("message leaks %q: %q", leaked, task.ProviderError.Message)
		}
	}
	if !strings.Contains(task.ProviderError.Message, "rejected") {
		t.Fatalf("message lost its content: %q", task.ProviderError.Message)
	}
	public := task.Public()
	if !strings.Contains(public.Error.Message, "新的请求编号") {
		t.Fatalf("failed task should tell the user to retry with a new request id: %q", public.Error.Message)
	}
}

func TestSubmitTransportErrorStaysIndeterminateWithoutSettlement(t *testing.T) {
	task, quota, _ := runSpeech(t, "")
	if task.Status != "indeterminate" || task.SettlementUnits != nil || len(quota.settled()) != 0 {
		t.Fatalf("lost transport must stay unresolved: %+v %v", task, quota.settled())
	}
	if task.ProviderError != nil {
		t.Fatalf("no supplier answer, no provider error: %+v", task.ProviderError)
	}
}

func TestProviderErrorAfterAudioOrTerminalStaysIndeterminate(t *testing.T) {
	chunk := "data: {\"code\":0,\"data\":\"" + base64.StdEncoding.EncodeToString(testMP3()) + "\"}\n"
	for name, body := range map[string]string{
		"after-audio":    chunk + "data: {\"code\":55000001,\"message\":\"late\"}\n",
		"after-terminal": chunk + "data: {\"code\":20000000}\ndata: {\"code\":55000001}\n",
		"known-code":     chunk + "data: {\"code\":45000000,\"message\":\"late\"}\n",
	} {
		t.Run(name, func(t *testing.T) {
			task, quota, _ := runSpeech(t, body)
			if task.Status != "indeterminate" || task.SettlementUnits != nil || len(quota.settled()) != 0 {
				t.Fatalf("possible output must stay unresolved: %+v %v", task, quota.settled())
			}
			if task.ProviderError == nil || task.ProviderError.Code == "" {
				t.Fatalf("provider code should be kept even when unresolved: %+v", task.ProviderError)
			}
		})
	}
}

func TestParseSpeechSSEErrorsBeforeAudio(t *testing.T) {
	for code, want := range map[string]string{"45000000": "media_provider_unauthorized", "40402003": "media_provider_rejected", "55000000": "speech_provider_rejected", "40000000": "speech_provider_rejected"} {
		out := ParseSpeechSSE(strings.NewReader("data: {\"code\":" + code + ",\"message\":\"nope\"}\n"))
		if out.Status != "failed" || out.ErrorCode != want || out.SettlementUnits == nil || *out.SettlementUnits != 0 {
			t.Fatalf("%s: %+v", code, out)
		}
		if out.ProviderError == nil || out.ProviderError.Code != code || out.ProviderError.Message != "nope" {
			t.Fatalf("%s: %+v", code, out.ProviderError)
		}
	}
	// A code below the error ranges is a protocol event, not a refusal.
	for _, code := range []string{"1", "20000001", "39999999"} {
		out := ParseSpeechSSE(strings.NewReader("data: {\"code\":" + code + ",\"message\":\"info\"}\n"))
		if out.Status != "indeterminate" || out.SettlementUnits != nil || out.ErrorCode != "speech_provider_failed" || out.ProviderError == nil || out.ProviderError.Code != code {
			t.Fatalf("%s: %+v", code, out)
		}
	}
	// A message of any other JSON type must not turn an explicit error into an invalid stream.
	out := ParseSpeechSSE(strings.NewReader("data: {\"code\":55000000,\"message\":{\"a\":1}}\n"))
	if out.Status != "failed" || out.ProviderError == nil || out.ProviderError.Message != "" {
		t.Fatalf("%+v", out)
	}
	// Garbage and a cut stream are not an explicit provider answer.
	for _, body := range []string{"data: not json\n", "data: {\"message\":\"no code\"}\n", ""} {
		if out := ParseSpeechSSE(strings.NewReader(body)); out.Status != "indeterminate" || out.SettlementUnits != nil || out.ProviderError != nil {
			t.Fatalf("%q: %+v", body, out)
		}
	}
}

func TestRejectedHTTPKeepsStatusAsProviderCode(t *testing.T) {
	out := rejectedHTTP(429)
	if out.ErrorCode != "media_provider_rate_limited" || out.ProviderError == nil || out.ProviderError.Code != "http_429" {
		t.Fatalf("%+v", out)
	}
	if out := rejectedHTTP(503); out.Status != "indeterminate" || out.ProviderError != nil {
		t.Fatalf("a server error does not prove the request was refused: %+v", out)
	}
}

func TestSanitizeProviderMessage(t *testing.T) {
	cases := map[string]string{
		"plain error text":                           "plain error text",
		"bad\x00\n\tvoice":                           "bad voice",
		"speaker S_x1 gone":                          "speaker [redacted] gone",
		"key abcdef1234567890 invalid":               "key [redacted] invalid",
		"see https://a.example/p?q=1 now":            "see [redacted] now",
		"authentication failed for resource":         "authentication failed for resource",
		"请求被拒绝":                                      "请求被拒绝",
		"\xff\xfebroken":                             "broken",
		strings.Repeat("word ", 100):                 strings.TrimSpace(strings.Repeat("word ", 100))[:providerMessageLimit],
		strings.Repeat("字", providerMessageLimit+50): strings.Repeat("字", providerMessageLimit),
	}
	for in, want := range cases {
		if got := SanitizeProviderMessage(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

type fakeReconcileStore struct {
	cutoff  time.Time
	limit   int
	execute bool
	calls   int
}

func (s *fakeReconcileStore) ReconcileUnresolvedAudio(_ context.Context, cutoff time.Time, limit int, execute bool) (ReconcileReport, error) {
	s.cutoff, s.limit, s.execute = cutoff, limit, execute
	s.calls++
	return ReconcileReport{ByErrorCode: map[string]int64{}, Executed: execute}, nil
}

func TestReconcilerReportsByDefaultAndUsesTwentyFourHours(t *testing.T) {
	t.Setenv("WXM_MEDIA_RECONCILE_EXECUTE", "")
	if ReconcileConfigFromEnv().Execute {
		t.Fatal("must report only by default")
	}
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	store := &fakeReconcileStore{}
	r := &Reconciler{Store: store, Config: ReconcileConfigFromEnv(), Now: func() time.Time { return now }}
	if _, err := r.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.execute || !store.cutoff.Equal(now.Add(-24*time.Hour)) || store.limit != ReconcileBatchLimit {
		t.Fatalf("%+v", store)
	}
	for _, off := range []string{"false", "1", "TRUE", "yes"} {
		t.Setenv("WXM_MEDIA_RECONCILE_EXECUTE", off)
		if ReconcileConfigFromEnv().Execute {
			t.Fatalf("%q must not enable execution", off)
		}
	}
	t.Setenv("WXM_MEDIA_RECONCILE_EXECUTE", "true")
	r.Config = ReconcileConfigFromEnv()
	if _, err := r.Run(context.Background()); err != nil || !store.execute {
		t.Fatal("explicit switch must execute", err)
	}
	if _, err := (&Reconciler{}).Run(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Fatal("no store must fail closed")
	}
	if stop := (&Reconciler{}).Start(); stop == nil {
		t.Fatal("stop func required")
	}
}

func TestPollingAnUnresolvedTaskKeepsItsCodeAndClock(t *testing.T) {
	store, quota := &imageTaskStore{}, &settleQuota{}
	owner := Owner{UserID: 1, APIKeyID: 2, GroupID: 3}
	touched := time.Now().UTC().Add(-48 * time.Hour)
	store.task = &Task{ID: "media_unresolved", Owner: owner, Kind: Audio, Model: SpeechModel, Status: "indeterminate", Error: &TaskError{Code: "speech_provider_failed"}, ProviderError: &ProviderError{Code: "55000001"}, CreatedAt: touched, UpdatedAt: touched, LeaseUntil: touched.Add(150 * time.Second), Usage: Usage{Quantity: 2}}
	engine := NewEngine(store, quota, audioRoutes{}, &OfficialSupplier{})
	for range 3 {
		task, err := engine.Get(context.Background(), owner, Audio, "media_unresolved")
		if err != nil || task.Status != "indeterminate" || task.Error.Code != "speech_provider_failed" {
			t.Fatalf("%+v %v", task, err)
		}
	}
	if !store.task.UpdatedAt.Equal(touched) || store.task.Error.Code != "speech_provider_failed" || len(quota.settled()) != 0 {
		t.Fatalf("polling rewrote an unresolved task: %+v", store.task)
	}
	// A task still marked running past its lease does become unresolved, once.
	store.task.Status, store.task.Error = "running", nil
	if task, err := engine.Get(context.Background(), owner, Audio, "media_unresolved"); err != nil || task.Status != "indeterminate" || task.Error.Code != "media_submit_indeterminate" {
		t.Fatalf("%+v %v", task, err)
	}
}

func TestProviderMessageNeverEchoesRequestText(t *testing.T) {
	input := "今天天气很好我们一起去公园散步吧"
	s := &OfficialSupplier{Client: fixtureClient(func(*http.Request) (*http.Response, error) {
		return response(200, "data: {\"code\":55000001,\"message\":\"bad text: 天气很好我们一起去公园 failed\"}\n"), nil
	})}
	out := s.speech(context.Background(), Provider{Kind: Audio, Key: "fixture"}, Owner{UserID: 1}, "request", Request{Model: SpeechModel, Input: input, Speed: 1})
	if out.Status != "failed" || out.ProviderError == nil || out.ProviderError.Code != "55000001" || strings.Contains(out.ProviderError.Message, "天气") {
		t.Fatalf("%+v", out)
	}
	for message, input := range map[string]string{"speaker unknown": "你好世界", "short 你好 text": "你好", "text 你好世界 bad": "你好世界"} {
		got := withholdEchoedInput(message, input)
		if (got == echoWithheld) != strings.Contains(message, "你好世界") {
			t.Fatalf("%q/%q -> %q", message, input, got)
		}
	}
}
