package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(url string) *Client {
	return &Client{BaseURL: url, Model: "m", HTTP: &http.Client{Timeout: 10 * time.Second}}
}

func TestCompleteEmptyOrTruncatedResponseGivesActionableError(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_RETRIES", "0")
	for _, tc := range []struct {
		name, body, want string
	}{
		{"empty body", "", "返回空响应体"},
		{"truncated json", `{"choices":[{"message":{"content":"hel`, "响应截断或不是合法 JSON"},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := testClient(s.URL).Complete(context.Background(), "generate", "s", "u")
		s.Close()
		if err == nil {
			t.Fatalf("%s: expected error", tc.name)
		}
		if !errors.Is(err, ErrTransient) {
			t.Fatalf("%s: expected transient error, got %v", tc.name, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want %q in %q", tc.name, tc.want, err.Error())
		}
		if strings.Contains(err.Error(), "unexpected end of JSON input: ") && strings.HasPrefix(err.Error(), "LLM 响应解析失败") {
			t.Fatalf("%s: old opaque error still returned", tc.name)
		}
	}
}

func TestCompleteRetriesTransientFailure(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_RETRIES", "1")
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(""))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`))
	}))
	defer s.Close()
	got, err := testClient(s.URL).Complete(context.Background(), "generate", "s", "u")
	if err != nil || got != "OK" || calls.Load() != 2 {
		t.Fatalf("retry failed: got=%q err=%v calls=%d", got, err, calls.Load())
	}
}

func TestCompleteDoesNotRetryClientError(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_RETRIES", "2")
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid api key"}}`))
	}))
	defer s.Close()
	_, err := testClient(s.URL).Complete(context.Background(), "generate", "s", "u")
	if err == nil || !strings.Contains(err.Error(), "LLM HTTP 401") || calls.Load() != 1 {
		t.Fatalf("4xx should not retry: err=%v calls=%d", err, calls.Load())
	}
}

func TestCompleteRetries5xxAndSurfacesModelError(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_RETRIES", "1")
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("upstream reset"))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"message":"model overload"}}`))
	}))
	defer s.Close()
	_, err := testClient(s.URL).Complete(context.Background(), "generate", "s", "u")
	if err == nil || !strings.Contains(err.Error(), "LLM 错误: model overload") || calls.Load() != 2 {
		t.Fatalf("5xx retry then model error: err=%v calls=%d", err, calls.Load())
	}
}

func TestCompleteSendsOptionalFieldsWhenConfigured(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_RETRIES", "0")
	t.Setenv("OPDEPLOY_LLM_MAX_TOKENS", "8192")
	t.Setenv("OPDEPLOY_LLM_JSON_MODE", "1")
	var body map[string]any
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}]}`))
	}))
	defer s.Close()
	if _, err := testClient(s.URL).Complete(context.Background(), "generate", "s", "u"); err != nil {
		t.Fatal(err)
	}
	if body["max_tokens"] != float64(8192) {
		t.Fatalf("max_tokens missing: %+v", body)
	}
	if rf, ok := body["response_format"].(map[string]any); !ok || rf["type"] != "json_object" {
		t.Fatalf("response_format missing: %+v", body)
	}
}

func TestTimeoutFromEnvBounds(t *testing.T) {
	t.Setenv("OPDEPLOY_LLM_TIMEOUT_SEC", "1")
	if d := TimeoutFromEnv(); d != 30*time.Second {
		t.Fatalf("min bound broken: %v", d)
	}
	t.Setenv("OPDEPLOY_LLM_TIMEOUT_SEC", "99999")
	if d := TimeoutFromEnv(); d != 3600*time.Second {
		t.Fatalf("max bound broken: %v", d)
	}
	t.Setenv("OPDEPLOY_LLM_TIMEOUT_SEC", "600")
	if d := TimeoutFromEnv(); d != 600*time.Second {
		t.Fatalf("custom timeout broken: %v", d)
	}
}

func TestExtractJSONToleratesCodeFence(t *testing.T) {
	m, err := ExtractJSON("```json\n{\"reply\":\"hi\",\"files\":{}}\n```")
	if err != nil || m["reply"] != "hi" {
		t.Fatalf("extract failed: %v %+v", err, m)
	}
}
