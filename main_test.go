package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthHandler(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	withClient(client, healthHandler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp["status"] != "ok" {
		t.Fatalf("expected ok, got %v", resp["status"])
	}
}

func TestToolsHandler(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/tools", nil)
	w := httptest.NewRecorder()
	withClient(client, toolsHandler)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	tools, ok := resp["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		t.Fatal("expected tools")
	}
}

func TestInvokeHandler_MethodNotAllowed(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/invoke", nil)
	w := httptest.NewRecorder()
	withClient(client, invokeHandler)(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", w.Code)
	}
}

func TestInvokeHandler_UnknownTool(t *testing.T) {
	client := NewClient("", "")
	body, _ := json.Marshal(map[string]interface{}{"tool": "xxx_unknown", "params": map[string]interface{}{}})
	req := httptest.NewRequest(http.MethodPost, "/invoke", bytes.NewReader(body))
	w := httptest.NewRecorder()
	withClient(client, invokeHandler)(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestClientReq_MockServer(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := NewClient(srv.URL, "test-key")
	res, err := client.req(context.Background(), "GET", "/health", nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res["status"] != "ok" {
		t.Fatalf("expected ok, got %v", res["status"])
	}
}

func TestLoggingMiddleware(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	loggingMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	})(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	rateLimitMiddleware(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestMetricsHandler(t *testing.T) {
	client := NewClient("", "")
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	withClient(client, func(w http.ResponseWriter, r *http.Request, c *Client) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"requests": 0, "errors": 0})
	})(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestNewClient_Defaults(t *testing.T) {
	c := NewClient("", "")
	if c.Endpoint != "http://127.0.0.1:9380" {
		t.Fatalf("unexpected endpoint: %s", c.Endpoint)
	}
	c2 := NewClient("example.com", "key")
	if c2.Endpoint != "https://example.com" {
		t.Fatalf("unexpected endpoint: %s", c2.Endpoint)
	}
}

func TestClientConnectionPool(t *testing.T) {
	c := NewClient("https://example.com", "key")
	if c.Client == nil {
		t.Fatal("client nil")
	}
	if c.Client.Transport == nil {
		t.Fatal("transport nil")
	}
}

func TestRAGFlowRealPathsAndRetrieval(t *testing.T) {
	var gotPaths []string
	var gotRetrieveBody map[string]interface{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/datasets", func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		json.NewEncoder(w).Encode(map[string]interface{}{"data": []interface{}{}})
	})
	mux.HandleFunc("/api/v1/retrieval", func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		json.NewDecoder(r.Body).Decode(&gotRetrieveBody)
		json.NewEncoder(w).Encode(map[string]interface{}{"chunks": []interface{}{map[string]interface{}{"content": "片段A"}}})
	})
	mux.HandleFunc("/api/v1/chats/chat-9/completions", func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.Method+" "+r.URL.Path)
		json.NewEncoder(w).Encode(map[string]interface{}{"answer": "真实回答"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "k")
	if _, err := callTool(context.Background(), c, "ragflow_datasets", map[string]interface{}{"page": float64(2), "page_size": float64(50)}); err != nil {
		t.Fatal(err)
	}
	if _, err := callTool(context.Background(), c, "ragflow_retrieve", map[string]interface{}{"dataset_id": "ds-1", "question": "如何部署"}); err != nil {
		t.Fatal(err)
	}
	if gotPaths[0] != "GET /api/v1/datasets?page=2&page_size=50" {
		t.Fatalf("datasets 路径/查询参数不对: %s", gotPaths[0])
	}
	if gotRetrieveBody["question"] != "如何部署" || len(gotRetrieveBody["dataset_ids"].([]interface{})) != 1 {
		t.Fatalf("retrieval body 不对: %+v", gotRetrieveBody)
	}
	res, err := callTool(context.Background(), c, "ragflow_chat", map[string]interface{}{"dataset_id": "ds-1", "question": "如何部署"})
	if err != nil || res["answer"] != "片段A" || res["mode"] != "retrieval_fallback" {
		t.Fatalf("检索回退失败: %+v err=%v", res, err)
	}
	res, err = callTool(context.Background(), c, "ragflow_chat", map[string]interface{}{"chat_id": "chat-9", "question": "你好"})
	if err != nil || res["answer"] != "真实回答" {
		t.Fatalf("chat completions 失败: %+v err=%v", res, err)
	}
}
