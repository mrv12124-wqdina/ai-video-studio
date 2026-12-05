package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestModelDraftGuard(t *testing.T) {
	p := project{Segments: []segment{{Text: "甲。"}, {Text: "乙。"}}}
	valid := analysisDraft{Roles: []role{{Name: "甲", Reference: "do not trust model references"}}, Shots: []analysisShot{{Index: 2, Prompt: "镜头乙"}, {Index: 1, Prompt: "镜头甲"}}}
	if e := validateDraft(&valid, p); e != nil || valid.Roles[0].Reference != "" {
		t.Fatal(e)
	}
	repeated := analysisDraft{Shots: []analysisShot{{Index: 1, Prompt: "甲"}, {Index: 1, Prompt: "甲"}}}
	if validateDraft(&repeated, p) == nil {
		t.Fatal("accepted missing index")
	}
	tags := []listedModel{{Name: "abc:latest", Size: 100}, {Name: "abc:cloud", Size: 100}, {Name: "remote:latest", Size: 100, Remote: "remote"}}
	if !isLocalModel("abc", tags) || isLocalModel("abc:cloud", tags) || isLocalModel("remote", tags) || isLocalModel("absent", tags) {
		t.Fatal("incorrect local model validation")
	}
}
func TestGraphInput(t *testing.T) {
	a := []byte(`{"1":{"class_type":"CLIPTextEncode","inputs":{"text":"{{SHOT_PROMPT}}"}}}`)
	g, e := readGraph(a)
	if e != nil {
		t.Fatal(e)
	}
	p := project{Segments: []segment{{Text: "原文", Prompt: "镜头指令"}}}
	if e = bindGraph(t.Context(), g, p, 0); e != nil || !strings.Contains(g["1"].Inputs["text"].(string), "原文") {
		t.Fatal("prompt not bound", e)
	}
	p.Roles = []role{{Name: "甲"}}
	g, _ = readGraph(a)
	if e = bindGraph(t.Context(), g, p, 0); e == nil {
		t.Fatal("allowed unbound character")
	}
	if _, e = readGraph([]byte(`{"1":{"class_type":"OpenAIAPIVideo","inputs":{}}}`)); e == nil {
		t.Fatal("allowed remote class")
	}
	var h comfyHistory
	if e = json.Unmarshal([]byte(`{"outputs":{"3":{"gifs":[{"filename":"a.mp4","type":"output","subfolder":"frames"}]}}}`), &h); e != nil {
		t.Fatal(e)
	}
	if file, e := returnedVideo(h); e != nil || file.Filename != "a.mp4" {
		t.Fatal(file, e)
	}
}
func TestReviewHTTP(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9999/abc/production/status", nil)
	w := httptest.NewRecorder()
	handler("127.0.0.1:9999", "abc", "ignored").ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("unexpected status %d", w.Code)
	}
}

func TestDialogueMustReachVideo(t *testing.T) {
	f := map[string]comfyNode{
		"10": {Class: "LoadAudio", Inputs: map[string]any{"audio": "{{DIALOGUE_AUDIO}}"}},
		"20": {Class: "LipSync", Inputs: map[string]any{"audio": []any{"10", 0}}},
		"30": {Class: "SaveVideo", Inputs: map[string]any{"video": []any{"20", 0}}},
	}
	if id, e := audioBinding(f); e != nil || id != "10" {
		t.Fatal(id, e)
	}
	f["30"].Inputs["video"] = []any{"50", 0}
	if _, e := audioBinding(f); e == nil {
		t.Fatal("accepted orphan audio")
	}
	f["10"].Inputs["other"] = "{{DIALOGUE_AUDIO}}"
	if _, e := audioBinding(f); e == nil {
		t.Fatal("accepted duplicate audio placeholder")
	}
}

func TestObviousSpeechCoverageAndPronoun(t *testing.T) {
	p := project{Segments: []segment{{Text: "梅兰说：“开灯。”"}}}
	draft := analysisDraft{Roles: []role{{Name: "梅兰"}, {Name: "她"}}, Shots: []analysisShot{{Index: 1, Prompt: "保留原景"}}}
	if validateDraft(&draft, p) == nil {
		t.Fatal("accepted a missing explicitly quoted line")
	}
	draft.Shots[0].Dialogue = []speechLine{{Role: "梅兰", Text: "开灯。"}}
	if e := validateDraft(&draft, p); e != nil || len(draft.Roles) != 1 {
		t.Fatal(e, draft.Roles)
	}
}

func TestDialogueMuxIsNotPictureConditioning(t *testing.T) {
	link := func(id string) []any { return []any{id, 0} }
	graph := map[string]comfyNode{
		"1": {Class: "LoadAudio", Inputs: map[string]any{"audio": "{{DIALOGUE_AUDIO}}"}},
		"2": {Class: "VAEDecode", Inputs: map[string]any{"samples": link("6")}},
		"3": {Class: "CreateVideo", Inputs: map[string]any{"images": link("2"), "audio": link("1")}},
		"4": {Class: "SaveVideo", Inputs: map[string]any{"video": link("3")}},
		"5": {Class: "LTXVAudioVAEEncode", Inputs: map[string]any{"audio": link("1")}},
		"6": {Class: "SamplerCustomAdvanced", Inputs: map[string]any{"latent_image": link("7")}},
		"7": {Class: "LTXVConcatAVLatent", Inputs: map[string]any{}},
	}
	if _, err := audioBinding(graph); err == nil {
		t.Fatal("CreateVideo mux alone accepted as conditioning")
	}
	graph["4"] = comfyNode{Class: "VHS_VideoCombine", Inputs: map[string]any{"images": link("2"), "audio": link("1")}}
	if _, err := audioBinding(graph); err == nil {
		t.Fatal("VHS_VideoCombine mux alone accepted as conditioning")
	}
	graph["7"].Inputs["audio_latent"] = link("5")
	if id, err := audioBinding(graph); id != "1" || err != nil {
		t.Fatal("approved WAV feeds the joint latent and video frames", id, err)
	}
}
