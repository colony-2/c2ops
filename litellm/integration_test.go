package litellm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type opEnvelope struct {
	Output  map[string]any `json:"output"`
	Metrics *struct {
		Version   int `json:"version"`
		Mutations []struct {
			Name       string            `json:"name"`
			Kind       string            `json:"kind"`
			NumberType string            `json:"number_type"`
			Op         string            `json:"op"`
			Unit       string            `json:"unit"`
			Value      int64             `json:"value"`
			Labels     map[string]string `json:"labels"`
		} `json:"mutations"`
	} `json:"metrics"`
}

type openAIRequest struct {
	Method string
	Path   string
	Header http.Header
	Body   map[string]any
	Raw    string
}

type openAIServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []openAIRequest
	handler  func(openAIRequest, int) (int, any)
}

func TestLiteLLMOpIntegration(t *testing.T) {
	server := newOpenAIServer(t, func(req openAIRequest, _ int) (int, any) {
		latest := latestUserContent(req.Body)
		content := "echo:" + latest
		if req.Body["response_format"] != nil {
			content = `{"answer":"structured","echo":"return structured data"}`
		}
		return http.StatusOK, chatCompletionResponse(modelName(req.Body), content)
	})
	defer server.Close()

	envVars := localOpenAIEnv(server)
	envVars["OPENAI_API_KEY"] = "dummy"

	t.Run("plain text response", func(t *testing.T) {
		env, stdout, stderr, err := runPackagedOp(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-4.1-mini",
			"prompt":   "hello world",
		}, envVars)
		require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
		require.Empty(t, filterIgnorablePythonOpStderr(stderr))
		require.Equal(t, "echo:hello world", env.Output["response"])
		require.Equal(t, "gpt-4.1-mini", env.Output["model"])

		usage := env.Output["usage"].(map[string]any)
		require.Equal(t, float64(5), usage["prompt_tokens"])
		require.Equal(t, float64(7), usage["completion_tokens"])
		require.Equal(t, float64(12), usage["total_tokens"])

		requests := server.Requests()
		require.NotEmpty(t, requests)
		require.Equal(t, "/v1/chat/completions", requests[0].Path)
		require.Equal(t, "hello world", latestUserContent(requests[0].Body))
	})

	t.Run("structured response", func(t *testing.T) {
		server.Reset()

		env, stdout, stderr, err := runPackagedOp(t, map[string]any{
			"provider": "openai",
			"model":    "gpt-4.1-mini",
			"prompt":   "return structured data",
			"response_schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"answer": map[string]any{"type": "string"},
					"echo":   map[string]any{"type": "string"},
				},
				"required": []string{"answer", "echo"},
			},
		}, envVars)
		require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
		require.Empty(t, filterIgnorablePythonOpStderr(stderr))

		response := env.Output["response"].(map[string]any)
		require.Equal(t, "structured", response["answer"])
		require.Equal(t, "return structured data", response["echo"])

		requests := server.Requests()
		require.Len(t, requests, 1)
		require.NotNil(t, requests[0].Body["response_format"])
	})
}

func TestPackagedUsageProvenance(t *testing.T) {
	if os.Getenv("C2OPS_TEST_FLAKE") == "" && os.Getenv("C2OPS_VERIFY_METRICS") != "1" {
		t.Skip("set C2OPS_TEST_FLAKE to the built candidate package")
	}
	assertUsage := func(t *testing.T, env opEnvelope, model, source string, want map[string]int64) {
		t.Helper()
		if len(want) == 0 {
			require.Nil(t, env.Metrics)
			return
		}
		require.NotNil(t, env.Metrics)
		require.Equal(t, 1, env.Metrics.Version)
		got := map[string]int64{}
		for _, metric := range env.Metrics.Mutations {
			require.Equal(t, "llm_tokens_total", metric.Name)
			require.Equal(t, "counter", metric.Kind)
			require.Equal(t, "int64", metric.NumberType)
			require.Equal(t, "{token}", metric.Unit)
			require.Equal(t, "add", metric.Op)
			key := metric.Labels["token_type"]
			require.Equal(t, map[string]string{"op": "litellm", "provider": "openai", "model": model, "model_source": source, "token_type": key}, metric.Labels)
			require.NotContains(t, got, key)
			got[key] = metric.Value
		}
		require.Equal(t, want, got)
	}
	for _, tc := range []struct {
		name                    string
		usage                   map[string]int64
		schema, reject, invalid bool
		want                    map[string]int64
	}{
		{"measured", map[string]int64{"prompt_tokens": 9007199254740993, "completion_tokens": 7}, false, false, false, map[string]int64{"input": 9007199254740993, "output": 7}},
		{"missing usage", nil, false, false, false, nil},
		{"partial usage", map[string]int64{"completion_tokens": 7}, false, false, false, map[string]int64{"output": 7}},
		{"hint retry", map[string]int64{"prompt_tokens": 11}, true, true, false, map[string]int64{"input": 11}},
		{"invalid JSON", map[string]int64{"prompt_tokens": 11}, true, false, true, map[string]int64{"input": 11}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newOpenAIServer(t, func(req openAIRequest, _ int) (int, any) {
				if tc.reject && req.Body["response_format"] != nil {
					return http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "schema not supported"}}
				}
				content := `{"answer":42}`
				if tc.invalid {
					content = "invalid"
				}
				body := chatCompletionResponse("gpt-4.1-mini", content)
				if tc.usage == nil {
					delete(body, "usage")
				} else {
					body["usage"] = tc.usage
				}
				return http.StatusOK, body
			})
			input := map[string]any{"provider": "openai", "model": "gpt-4.1-mini", "prompt": "fixture"}
			if tc.schema {
				input["response_schema"] = map[string]any{"type": "object"}
			}
			envVars := localOpenAIEnv(server)
			envVars["OPENAI_API_KEY"] = "dummy"
			env, stdout, stderr, err := runPackagedOp(t, input, envVars)
			if tc.invalid {
				require.Error(t, err)
				require.Nil(t, env.Output)
			} else {
				require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
			}
			assertUsage(t, env, "gpt-4.1-mini", "reported", tc.want)
			if tc.reject {
				require.Contains(t, stderr, "Give Feedback / Get Help")
				requests := server.Requests()
				require.Len(t, requests, 2)
				require.NotNil(t, requests[0].Body["response_format"])
				require.Nil(t, requests[1].Body["response_format"])
			}
		})
	}
	for _, test := range []struct{ name, reported, configured, model, source string }{
		{"reported hostname", "gpt-gateway.internal", "gpt-4.1-mini", "gpt-4.1-mini", "configured"},
		{"both hostnames", "gpt-4.1.internal", "gpt-gateway.internal", "unknown", "unknown"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := newOpenAIServer(t, func(req openAIRequest, _ int) (int, any) {
				require.Equal(t, test.configured, req.Body["model"])
				body := chatCompletionResponse(test.reported, "answer")
				body["usage"] = map[string]int64{"prompt_tokens": 11}
				return http.StatusOK, body
			})
			input := map[string]any{"provider": "openai", "model": test.configured, "prompt": "fixture"}
			envVars := localOpenAIEnv(server)
			envVars["OPENAI_API_KEY"] = "dummy"
			env, stdout, stderr, err := runPackagedOp(t, input, envVars)
			require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
			require.Equal(t, test.reported, env.Output["model"])
			assertUsage(t, env, test.model, test.source, map[string]int64{"input": 11})
		})
	}
	t.Run("unverified Ollama estimates", func(t *testing.T) {
		server := newOpenAIServer(t, func(req openAIRequest, _ int) (int, any) {
			require.Equal(t, "/api/chat", req.Path)
			return http.StatusOK, map[string]any{"model": "llama3", "message": map[string]string{"role": "assistant", "content": "some estimated output tokens"}, "done": true, "done_reason": "stop"}
		})
		env, stdout, stderr, err := runPackagedOp(t, map[string]any{"provider": "openai", "model": "ollama_chat/llama3", "prompt": "some estimated input tokens"}, map[string]string{"OLLAMA_API_BASE": server.server.URL})
		require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
		usage := env.Output["usage"].(map[string]any)
		require.Positive(t, usage["prompt_tokens"].(float64))
		require.Positive(t, usage["completion_tokens"].(float64))
		assertUsage(t, env, "", "", nil)
	})
	t.Run("unmetered failure guidance", func(t *testing.T) {
		server := newOpenAIServer(t, func(req openAIRequest, _ int) (int, any) {
			require.Equal(t, "/api/chat", req.Path)
			return http.StatusBadRequest, map[string]any{"error": "ollama fixture failure"}
		})
		input := map[string]any{"provider": "ollama_chat", "model": "llama3", "prompt": "fixture"}
		env, stdout, stderr, err := runPackagedOp(t, input, map[string]string{"OLLAMA_API_BASE": server.server.URL})
		require.Error(t, err)
		require.NotEmpty(t, server.Requests())
		require.Empty(t, stdout)
		require.Contains(t, stderr, "ollama fixture failure")
		require.Contains(t, stderr, "Give Feedback / Get Help")
		require.Contains(t, stderr, "LiteLLM.Info:")
		assertUsage(t, env, "", "", nil)
	})
}

func newOpenAIServer(t *testing.T, handler func(openAIRequest, int) (int, any)) *openAIServer {
	t.Helper()

	s := &openAIServer{handler: handler}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			writeJSONResponse(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "gpt-4.1", "object": "model"},
					{"id": "gpt-4.1-mini", "object": "model"},
					{"id": "gpt-4o-mini", "object": "model"},
				},
			})
			return
		}

		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
			return
		}

		var body map[string]any
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &body); err != nil {
				writeJSONResponse(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
				return
			}
		}

		req := openAIRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Header: r.Header.Clone(),
			Body:   body,
			Raw:    string(raw),
		}

		s.mu.Lock()
		index := len(s.requests)
		s.requests = append(s.requests, req)
		s.mu.Unlock()

		status, response := s.handler(req, index)
		writeJSONResponse(w, status, response)
	}))
	return s
}

func (s *openAIServer) BaseURL() string {
	return s.server.URL + "/v1"
}

func (s *openAIServer) Requests() []openAIRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]openAIRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func (s *openAIServer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

func (s *openAIServer) Close() {
	s.server.Close()
}

func runPackagedOp(t *testing.T, input any, extraEnv map[string]string) (opEnvelope, string, string, error) {
	t.Helper()

	payload, err := json.Marshal(input)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", filepath.Join(opDir(t), "..", "scripts", "op_test.py"),
		"run", "nix:github:colony-2/c2ops/published#litellm")
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Env = testEnv(extraEnv)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err = cmd.Run()

	var env opEnvelope
	if strings.TrimSpace(stdout.String()) != "" {
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &env), "stdout=%s", stdout.String())
	}

	return env, stdout.String(), stderr.String(), err
}

func testEnv(extraEnv map[string]string) []string {
	envMap := map[string]string{}
	for _, entry := range os.Environ() {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}
	for key, value := range extraEnv {
		envMap[key] = value
	}
	env := make([]string, 0, len(envMap))
	for key, value := range envMap {
		env = append(env, fmt.Sprintf("%s=%s", key, value))
	}
	return env
}

func opDir(t *testing.T) string {
	t.Helper()

	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}

func localOpenAIEnv(server *openAIServer) map[string]string {
	return map[string]string{
		"OPENAI_BASE_URL": server.BaseURL(),
		"OPENAI_API_BASE": server.BaseURL(),
	}
}

func writeJSONResponse(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func chatCompletionResponse(model string, content string) map[string]any {
	return map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion",
		"created": 1,
		"model":   model,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": content,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]any{
			"prompt_tokens":     5,
			"completion_tokens": 7,
			"total_tokens":      12,
		},
	}
}

func modelName(body map[string]any) string {
	if model, ok := body["model"].(string); ok && model != "" {
		return model
	}
	return "gpt-4.1"
}

func latestUserContent(body map[string]any) string {
	messages, _ := body["messages"].([]any)
	latest := ""
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		if message["role"] != "user" {
			continue
		}
		if content, ok := message["content"].(string); ok {
			latest = content
		}
	}
	return latest
}

func filterIgnorablePythonOpStderr(stderr string) string {
	lines := strings.Split(stderr, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Downloading ") {
			continue
		}
		if strings.HasPrefix(trimmed, "Downloaded ") {
			continue
		}
		if strings.HasPrefix(trimmed, "Installed ") {
			continue
		}
		filtered = append(filtered, trimmed)
	}
	return strings.Join(filtered, "\n")
}
