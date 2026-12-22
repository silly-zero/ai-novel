package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewOpenAIEmbedderUsesIndependentConfiguration(t *testing.T) {
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			t.Errorf("request path = %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer embedding-test-key" {
			t.Error("request did not use embedding API key")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		requests <- body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[0.5,0.25],"index":0}],"model":"embedding-test-model","usage":{"prompt_tokens":1,"total_tokens":1}}`))
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	vector, err := embedder.EmbedText(context.Background(), "text")
	if err != nil {
		t.Fatalf("EmbedText returned error: %v", err)
	}
	if len(vector) != 2 || vector[0] != 0.5 || vector[1] != 0.25 {
		t.Fatalf("vector = %#v", vector)
	}
	body := <-requests
	if body["model"] != "embedding-test-model" {
		t.Fatalf("request body = %#v", body)
	}
}

func TestNewOpenAIEmbedderAppliesTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	embedder.retryPolicy = retryPolicy{maxAttempts: 1}
	_, err = embedder.EmbedText(context.Background(), "text")
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) || !providerErr.Retryable {
		t.Fatalf("EmbedText error = %v, want retryable provider timeout", err)
	}
}

func TestEmbedBatchSplitsIntoBatchesAndKeepsOrder(t *testing.T) {
	var batchSizes []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		batchSizes = append(batchSizes, len(body.Input))
		// 每个文本用其 rune 数作为向量值，便于断言返回顺序与输入一致。
		data := make([]map[string]any, 0, len(body.Input))
		for index, text := range body.Input {
			data = append(data, map[string]any{
				"index":     index,
				"embedding": []float64{float64(len([]rune(text)))},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "embedding-test-model"})
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	embedder.retryPolicy = retryPolicy{maxAttempts: 1}
	// 13 条文本，默认批大小 10：应拆成 10 + 3 两次请求。
	texts := make([]string, 0, 13)
	for i := 0; i < 13; i++ {
		texts = append(texts, strings.Repeat("字", i+1))
	}
	vectors, err := embedder.EmbedBatch(context.Background(), texts)
	if err != nil {
		t.Fatalf("EmbedBatch returned error: %v", err)
	}
	if len(vectors) != 13 {
		t.Fatalf("vectors = %d, want 13", len(vectors))
	}
	for i, vector := range vectors {
		if len(vector) != 1 || vector[0] != float32(i+1) {
			t.Fatalf("vector[%d] = %#v, want [%d] (order preserved)", i, vector, i+1)
		}
	}
	if len(batchSizes) != 2 || batchSizes[0] != 10 || batchSizes[1] != 3 {
		t.Fatalf("batch sizes = %v, want [10 3]", batchSizes)
	}
}

func TestEmbedBatchRejectsBatchSizeLimitAndReturnsError(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Input) > 10 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"batch size is invalid, it should not be larger than 10"}}`))
			return
		}
		data := make([]map[string]any, 0, len(body.Input))
		for index := range body.Input {
			data = append(data, map[string]any{"index": index, "embedding": []float64{1}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "embedding-test-model"})
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	embedder.retryPolicy = retryPolicy{maxAttempts: 1}
	texts := make([]string, 13)
	for i := range texts {
		texts[i] = "text"
	}
	if _, err := embedder.EmbedBatch(context.Background(), texts); err != nil {
		t.Fatalf("EmbedBatch returned error: %v", err)
	}
	// 默认批大小 10 下不应触发服务端 400（服务端只在 >10 时报错）：13 条应拆成 10 + 3 两次。
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
}

func TestEmbedBatchRejectsEmptyInput(t *testing.T) {
	embedder := &OpenAIEmbedder{batchSize: 10, retryPolicy: retryPolicy{maxAttempts: 1}}
	if _, err := embedder.EmbedBatch(context.Background(), nil); err == nil {
		t.Fatal("empty input was accepted")
	}
}

func TestEmbedBatchFailsWholeBatchWhenSubBatchErrors(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if calls == 2 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		data := make([]map[string]any, 0, len(body.Input))
		for index := range body.Input {
			data = append(data, map[string]any{"index": index, "embedding": []float64{1}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "embedding-test-model"})
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	embedder.retryPolicy = retryPolicy{maxAttempts: 1}
	texts := make([]string, 13)
	for i := range texts {
		texts[i] = "text"
	}
	vectors, err := embedder.EmbedBatch(context.Background(), texts)
	if err == nil || vectors != nil {
		t.Fatalf("EmbedBatch = (%#v, %v), want (nil, error) when a sub-batch fails", vectors, err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 (first sub-batch ok, second fails)", calls)
	}
}

func TestEmbedBatchRejectsMismatchedSubBatchCount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 无论请求多少条都只返回 1 条，模拟服务端截断/异常响应。
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"embedding":[1],"index":0}],"model":"embedding-test-model"}`))
	}))
	defer server.Close()

	embedder, err := NewOpenAIEmbedder(context.Background(), EmbeddingConfig{
		APIKey:  "embedding-test-key",
		BaseURL: server.URL,
		Model:   "embedding-test-model",
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("NewOpenAIEmbedder returned error: %v", err)
	}
	embedder.retryPolicy = retryPolicy{maxAttempts: 1}
	if _, err := embedder.EmbedBatch(context.Background(), []string{"a", "b", "c"}); err == nil {
		t.Fatal("mismatched vector count was accepted")
	}
}
