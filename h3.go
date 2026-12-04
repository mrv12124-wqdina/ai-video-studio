package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const h3Model = "minimax_h3_ref2va_pruned_int8_convrot.safetensors"

func h3Canvas(b []byte) bool {
	var g struct {
		Nodes []struct {
			Type    string
			Widgets []json.RawMessage `json:"widgets_values"`
		}
	}
	if json.Unmarshal(b, &g) != nil || len(g.Nodes) == 0 {
		return false
	}
	present := map[string]bool{}
	for _, n := range g.Nodes {
		present[n.Type] = true
		if n.Type == "UNETLoader" && len(n.Widgets) > 0 && string(n.Widgets[0]) == strconv.Quote(h3Model) {
			present[h3Model] = true
		}
	}
	return present[h3Model] && present["MiniMaxH3ReferenceToVideo"] && present["SaveVideo"] && present["VAEDecodeAudio"]
}

// Builds a fixed native graph. A canvas is recognized as a template only;
// its prompts, filenames, nodes and wires are never executed or carried over.
func h3Graph(p project, i int, scene bool, speechSeconds float64) (map[string]comfyNode, string, error) {
	s := p.Segments[i]
	withAudio := speechSeconds > 0
	g := map[string]comfyNode{}
	put := func(id, class string, v map[string]any) { g[id] = comfyNode{Class: class, Inputs: v} }
	link := func(id string, slot int) []any { return []any{id, slot} }
	put("1", "UNETLoader", map[string]any{"unet_name": h3Model, "weight_dtype": "default"})
	put("2", "CLIPLoader", map[string]any{"clip_name": "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors", "type": "minimax", "device": "default"})
	put("3", "VAELoader", map[string]any{"vae_name": "minimax_h3_video_vae_int8_convrot.safetensors"})
	put("4", "VAELoader", map[string]any{"vae_name": "minimax_h3_audio_vae_fp32.safetensors"})
	input := map[string]any{"clip": link("2", 0), "vae": link("3", 0), "audio_vae": link("4", 0), "prompt": "{{SHOT_PROMPT}}", "width": 1344, "height": 768, "length": 124, "ref_image_size": "match"}
	// Preserve the user's time to speak, rounding up to a native H3 frame count.
	if withAudio {
		frames := int(math.Ceil((speechSeconds + 0.20) * 24))
		if frames > 362 {
			return nil, "", fmt.Errorf("这镜对白超过 H3 单镜时长，请拆分分镜但保留全部台词")
		}
		if frames > 124 {
			input["length"] = 5 + 17*((frames-5+16)/17)
		}
	}
	put("5", "MiniMaxH3ReferenceToVideo", input)
	put("6", "RandomNoise", map[string]any{"noise_seed": 17293 + i})
	put("7", "KSamplerSelect", map[string]any{"sampler_name": "res_multistep"})
	put("8", "BasicScheduler", map[string]any{"model": link("1", 0), "scheduler": "simple", "steps": 20, "denoise": 1})
	put("9", "BasicGuider", map[string]any{"model": link("1", 0), "conditioning": link("5", 0)})
	put("10", "SamplerCustomAdvanced", map[string]any{"noise": link("6", 0), "guider": link("9", 0), "sampler": link("7", 0), "sigmas": link("8", 0), "latent_image": link("5", 1)})
	put("11", "VAEDecode", map[string]any{"samples": link("10", 0), "vae": link("3", 0)})
	put("12", "VAEDecodeAudio", map[string]any{"samples": link("10", 0), "vae": link("4", 0)})
	put("13", "CreateVideo", map[string]any{"images": link("11", 0), "fps": 24, "audio": link("12", 0)})
	put("14", "SaveVideo", map[string]any{"video": link("13", 0), "filename_prefix": "video/NovelStudio_H3", "format": "mp4"})
	var tags strings.Builder
	n := 0
	addImage := func(token, label string) error {
		if n == 9 {
			return fmt.Errorf("H3 R2V 每镜最多 9 张参考图，请拆分当前分镜")
		}
		id := strconv.Itoa(100 + n)
		put(id, "LoadImage", map[string]any{"image": token})
		input["ref_images.ref_image_"+strconv.Itoa(n)] = link(id, 0)
		n++
		fmt.Fprintf(&tags, "\n<Picture %d>：%s", n, label)
		return nil
	}
	for j, r := range p.Roles {
		active := len(p.Roles) == 1 || strings.Contains(s.Text, r.Name) || strings.Contains(s.Prompt, r.Name)
		for _, line := range s.Dialogue {
			if line.Role == r.Name {
				active = true
			}
		}
		if active {
			if e := addImage(fmt.Sprintf("{{ROLE_%d_IMAGE}}", j+1), "人物 "+r.Name+"，以图为准保持身份和外观。"); e != nil {
				return nil, "", e
			}
		}
	}
	if len(p.Roles) > 0 && n == 0 {
		return nil, "", fmt.Errorf("分镜没有明确写出登场角色；请在分镜提示词里写出角色名，再生成参考图版本")
	}
	if scene {
		if e := addImage("{{SCENE_IMAGE}}", "场景参考，沿用地点、布局和布景；不要把图里的人引入镜头。"); e != nil {
			return nil, "", e
		}
	}
	if n == 0 {
		return nil, "", fmt.Errorf("R2V 至少需要一张已确认的人物参考图或场景参考图")
	}
	if withAudio {
		put("15", "LoadAudio", map[string]any{"audio": "{{DIALOGUE_AUDIO}}"})
		input["ref_audios.ref_audio_0"] = link("15", 0)
		tags.WriteString("\n<Audio 1>：已确认的对白；按录音文字、说话顺序与节奏表演，不要增加对白。")
	}
	return g, tags.String(), nil
}

// Discover the specified loopback port or the two defaults. Do not POST any
// footage or prompts until the H3 node and its exact models are present.
func locateH3(ctx context.Context, g map[string]comfyNode) (string, error) {
	type nodeInfo struct {
		Input struct{ Required map[string][]json.RawMessage }
	}
	var sawH3 bool
	var modelIssue error
	for _, base := range comfyCandidates(ctx, true) {
		probe, done := context.WithTimeout(ctx, 4*time.Second)
		var info map[string]nodeInfo
		err := localJSON(probe, http.MethodGet, base+"/object_info/MiniMaxH3ReferenceToVideo", nil, &info)
		if err != nil {
			done()
			continue
		}
		if _, ok := info["MiniMaxH3ReferenceToVideo"]; !ok {
			done()
			continue
		}
		sawH3 = true
		var missing []string
		for _, m := range []struct{ id, key string }{{"1", "unet_name"}, {"2", "clip_name"}, {"3", "vae_name"}, {"4", "vae_name"}} {
			node := g[m.id]
			wanted := node.Inputs[m.key].(string)
			var schema map[string]nodeInfo
			err := localJSON(probe, http.MethodGet, base+"/object_info/"+node.Class, nil, &schema)
			choices := schema[node.Class].Input.Required[m.key]
			var installed []string
			if err != nil || len(choices) == 0 || json.Unmarshal(choices[0], &installed) != nil {
				missing = append(missing, wanted)
				continue
			}
			found := false
			for _, x := range installed {
				if x == wanted {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, wanted)
			}
		}
		done()
		if len(missing) == 0 {
			return base, nil
		}
		modelIssue = fmt.Errorf("本机 ComfyUI 缺少以下 H3 模型（未提交生成）：%s", strings.Join(missing, "，"))
	}
	if sawH3 && modelIssue != nil {
		return "", modelIssue
	}
	if chosen, ok := ctx.Value(comfyPortKey{}).(string); ok {
		return "", fmt.Errorf("在 %s 找不到 H3 R2V 节点，未提交生成", chosen)
	}
	return "", fmt.Errorf("在本机 ComfyUI 默认端口 8000 或 8188 找不到 H3 R2V 节点；请打开已导入模板的 ComfyUI")
}
