package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeComfy func(r *http.Request) (*http.Response, error)

func (f fakeComfy) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNativeH3CanvasConversion(t *testing.T) {
	canvas := []byte(`{"nodes":[{"type":"MiniMaxH3ReferenceToVideo"},{"type":"UNETLoader","widgets_values":["minimax_h3_ref2va_pruned_int8_convrot.safetensors"]},{"type":"SaveVideo"},{"type":"VAEDecodeAudio"},{"type":"UntrustedExample"}]}`)
	if filename := os.Getenv("H3_CANVAS_TEST_FILE"); filename != "" {
		var e error
		canvas, e = os.ReadFile(filename)
		if e != nil {
			t.Fatal(e)
		}
	}
	if !h3Canvas(canvas) || h3Canvas([]byte(`{"nodes":[{"type":"MiniMaxH3ReferenceToVideo"}]}`)) {
		t.Fatal("wrong canvas recognition")
	}
	p := project{Segments: []segment{{Text: "原文", Dialogue: []speechLine{{Role: "林", Text: "按原文"}}}}, Roles: []role{{Name: "林", Reference: "data:image/png;base64,AA=="}}}
	g, tags, e := h3Graph(p, 0, true, 7.1)
	if e != nil {
		t.Fatal(e)
	}
	raw, _ := json.Marshal(g)
	if !strings.Contains(tags, "<Picture 1>：人物 林") || !strings.Contains(tags, "<Picture 2>：场景参考") || !strings.Contains(tags, "<Audio 1>") || strings.Contains(string(raw), "UntrustedExample") {
		t.Fatal(tags)
	}
	input := g["5"].Inputs
	frame := input["length"].(int)
	if frame%17 != 5 || float64(frame)/24 < 7.1 || frame >= 362 || input["height"] != 768 {
		t.Fatal(input)
	}
	if _, e = audioBinding(g); e != nil {
		t.Fatal(e)
	}
	if _, _, e = h3Graph(p, 0, true, 15.9); e == nil {
		t.Fatal("accepted overlong dialogue")
	}
	seen := 0
	ready := false
	uploads := 0
	submitted := false
	original := localModels
	t.Cleanup(func() { localModels = original })
	localModels = &http.Client{Transport: fakeComfy(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:8000" {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		var body string
		switch r.URL.Path {
		case "/object_info/MiniMaxH3ReferenceToVideo":
			body = `{"MiniMaxH3ReferenceToVideo":{}}`
		case "/object_info/UNETLoader":
			body = `{"UNETLoader":{"input":{"required":{"unet_name":[["wrong-model.safetensors"]]}}}}`
			if ready {
				body = strings.Replace(body, "wrong-model.safetensors", h3Model, 1)
			}
		case "/object_info/CLIPLoader":
			body = `{"CLIPLoader":{"input":{"required":{"clip_name":[["qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors"]]}}}}`
		case "/object_info/VAELoader":
			body = `{"VAELoader":{"input":{"required":{"vae_name":[["minimax_h3_video_vae_int8_convrot.safetensors","minimax_h3_audio_vae_fp32.safetensors"]]}}}}`
		case "/upload/image":
			if !ready {
				seen++
			}
			uploads++
			body = fmt.Sprintf(`{"name":"input-%d","subfolder":""}`, uploads)
		case "/prompt":
			if !ready {
				seen++
			}
			var request struct{ Prompt map[string]comfyNode }
			if e := json.NewDecoder(r.Body).Decode(&request); e != nil {
				t.Fatal(e)
			}
			cond := request.Prompt["5"].Inputs
			prompt, _ := cond["prompt"].(string)
			if uploads != 3 || !strings.Contains(prompt, "<Picture 2>") || !strings.Contains(prompt, "<Audio 1>") || !strings.Contains(prompt, "乙") || request.Prompt["15"].Inputs["audio"] != "input-1" {
				t.Fatal(uploads, cond, request.Prompt["15"])
			}
			submitted = true
			body = `{"prompt_id":"h3-test"}`
		case "/history/h3-test":
			body = `{"h3-test":{"status":{"status_str":"success","completed":true},"outputs":{"14":{"images":[{"filename":"shot.mp4","type":"output","subfolder":"video"}],"animated":[true]}}}}`
		case "/view":
			body = "test transport fixture"
		default:
			seen++
			body = "{}"
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	err := executeComfy(t.Context(), canvas, p, 0, "unused", "unused", "data:image/png;base64,AA==", 7.1)
	if err == nil || !strings.Contains(err.Error(), h3Model) || seen != 0 {
		t.Fatal(err, seen)
	}
	ready = true
	p.Roles[0].Reference = "data:image/png;base64,AA=="
	p.Segments[0].Text = "甲说：乙"
	dir := t.TempDir()
	wav := filepath.Join(dir, "speech.wav")
	if e := os.WriteFile(wav, make([]byte, 64), 0600); e != nil {
		t.Fatal(e)
	}
	mp4 := filepath.Join(dir, "clip.mp4")
	if e := executeComfy(t.Context(), canvas, p, 0, mp4, wav, "data:image/png;base64,AA==", 7.1); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(mp4)
	if e != nil || !submitted || string(b) != "test transport fixture" {
		t.Fatal(e, submitted)
	}
}
