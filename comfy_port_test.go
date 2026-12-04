package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestGenericComfyDesktopFallback(t *testing.T) {
	const good = "127.0.0.1:8000"
	requests := []string{}
	orig := localModels
	t.Cleanup(func() { localModels = orig })
	localModels = &http.Client{Transport: fakeComfy(func(r *http.Request) (*http.Response, error) {
		requests = append(requests, r.Method+" "+r.URL.Host+r.URL.Path)
		var body string
		status := 200
		if r.URL.Host == "127.0.0.1:8188" && r.URL.Path == "/system_stats" {
			body = `{"system":{"os":"windows"},"service":"not ComfyUI"}`
		} else if r.URL.Host != good {
			t.Fatalf("unexpected host: %s", r.URL.Host)
		} else {
			switch r.URL.Path {
			case "/system_stats":
				body = `{"system":{"os":"win32"},"devices":[{"name":"mock GPU","type":"cuda"}]}`
			case "/upload/image":
				body = `{"name":"role.png"}`
			case "/prompt":
				var req struct{ Prompt map[string]comfyNode }
				if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
					t.Fatal(e)
				}
				if req.Prompt["3"].Inputs["image"] != "role.png" ||
					!strings.Contains(req.Prompt["1"].Inputs["text"].(string), "原文") {
					t.Fatal("unbound role or text", req)
				}
				body = `{"prompt_id":"port-8000"}`
			case "/history/port-8000":
				body = `{"port-8000":{"status":{"completed":true},"outputs":{"2":{"images":[{"filename":"port.mp4","type":"output"}]}}}}`
			case "/view":
				body = "simulated movie output"
			default:
				status, body = 404, "{}"
			}
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	p := project{Segments: []segment{{Text: "原文"}}, Roles: []role{{Name: "甲", Reference: "data:image/png;base64,AA=="}}}
	req := httptest.NewRequest(http.MethodPost, "/production/render", strings.NewReader(`{"1":{"class_type":"CLIPTextEncode","inputs":{"text":"{{SHOT_PROMPT}}"}},"2":{"class_type":"SaveVideo","inputs":{}},"3":{"class_type":"LoadImage","inputs":{"image":"{{ROLE_1_IMAGE}}"}}}`))
	dst := filepath.Join(t.TempDir(), "output.mp4")
	if e := renderLocal(t.Context(), req, p, 0, dst, "", 0); e != nil {
		t.Fatal(e)
	}
	want := []string{"GET 127.0.0.1:8188/system_stats", "GET " + good + "/system_stats", "POST " + good + "/upload/image", "POST " + good + "/prompt", "GET " + good + "/history/port-8000", "GET " + good + "/view"}
	if !reflect.DeepEqual(want, requests) {
		t.Fatalf("got %v, want %v", requests, want)
	}
	if b, e := os.ReadFile(dst); e != nil || string(b) != "simulated movie output" {
		t.Fatal(e)
	}
}

func TestComfyExplicitPortOnlyAndLoopback(t *testing.T) {
	orig := localModels
	count := 0
	t.Cleanup(func() { localModels = orig })
	localModels = &http.Client{Transport: fakeComfy(func(r *http.Request) (*http.Response, error) {
		count++
		if r.URL.Host != "127.0.0.1:8123" || r.URL.Path != "/system_stats" || r.Method != http.MethodGet {
			t.Fatal(r.URL, r.Method)
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	ctx, e := comfyWithPort(t.Context(), "8123")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = locateComfy(ctx); e == nil || count != 1 || !strings.Contains(e.Error(), "8123") {
		t.Fatal(e, count)
	}
	for _, bad := range []string{"0", "65536", "http://127.0.0.1:8000", "192.0.2.5:8000", "8000/", "8e3"} {
		if _, e = comfyWithPort(t.Context(), bad); e == nil {
			t.Fatal("accepted", bad)
		}
	}
}
