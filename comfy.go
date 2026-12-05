package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const comfyBase = "http://127.0.0.1:8188"

type comfyTargetKey struct{}

func targetComfy(ctx context.Context) string {
	if base, ok := ctx.Value(comfyTargetKey{}).(string); ok {
		return base
	}
	return comfyBase
}

const comfyDesktopBase = "http://127.0.0.1:8000"

type comfyPortKey struct{}

func comfyWithPort(ctx context.Context, raw string) (context.Context, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ctx, nil
	}
	port, e := strconv.Atoi(raw)
	if e != nil || port < 1 || port > 65535 || strconv.Itoa(port) != raw {
		return ctx, errors.New("ComfyUI 本机端口应为 1 到 65535 的数字，不能填网页地址")
	}
	return context.WithValue(ctx, comfyPortKey{}, "http://127.0.0.1:"+raw), nil
}

func comfyCandidates(ctx context.Context, desktopFirst bool) []string {
	if chosen, ok := ctx.Value(comfyPortKey{}).(string); ok {
		return []string{chosen}
	}
	if desktopFirst {
		return []string{comfyDesktopBase, comfyBase}
	}
	return []string{comfyBase, comfyDesktopBase}
}

func locateComfy(ctx context.Context) (string, error) {
	for _, base := range comfyCandidates(ctx, false) {
		probe, stop := context.WithTimeout(ctx, 3*time.Second)
		var stats struct {
			System struct {
				OS string `json:"os"`
			} `json:"system"`
			Devices []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"devices"`
		}
		e := localJSON(probe, http.MethodGet, base+"/system_stats", nil, &stats)
		stop()
		if e == nil && stats.System.OS != "" && len(stats.Devices) > 0 &&
			stats.Devices[0].Name != "" && stats.Devices[0].Type != "" {
			return base, nil
		}
	}
	if chosen, ok := ctx.Value(comfyPortKey{}).(string); ok {
		return "", fmt.Errorf("未在 %s 找到运行中的 ComfyUI；未提交生成", chosen)
	}
	return "", errors.New("未在默认端口 8188 或 8000 找到运行中的 ComfyUI。先启动 ComfyUI；如果使用其他端口，请在上方填入端口号")
}

var localModels = &http.Client{
	Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, ResponseHeaderTimeout: 7 * time.Minute},
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

type comfyNode struct {
	Class  string         `json:"class_type"`
	Inputs map[string]any `json:"inputs"`
	Meta   map[string]any `json:"_meta,omitempty"`
}
type comfyFile struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}
type comfyHistory struct {
	Status struct {
		State    string            `json:"status_str"`
		Complete bool              `json:"completed"`
		Messages []json.RawMessage `json:"messages"`
	} `json:"status"`
	Outputs map[string]map[string]json.RawMessage `json:"outputs"`
}

var tokenRole = regexp.MustCompile(`^\{\{ROLE_([1-9][0-9]*)_IMAGE\}\}$`)
var comfyID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

func localRequest(ctx context.Context, method, target, contentType string, body io.Reader) (*http.Response, error) {
	req, e := http.NewRequestWithContext(ctx, method, target, body)
	if e != nil {
		return nil, e
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, e := localModels.Do(req)
	if e != nil {
		return nil, fmt.Errorf("无法连接本机模型：%v", e)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, fmt.Errorf("本机模型拒绝请求（%d）：%s", resp.StatusCode, tail(string(b), 1000))
	}
	return resp, nil
}
func localJSON(ctx context.Context, method, target string, body any, dst any) error {
	var data io.Reader
	if body != nil {
		b, e := json.Marshal(body)
		if e != nil {
			return e
		}
		data = bytes.NewReader(b)
	}
	resp, e := localRequest(ctx, method, target, "application/json", data)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(dst)
}

func postReference(ctx context.Context, data string) (string, error) {
	parts := strings.SplitN(data, ",", 2)
	if len(parts) != 2 {
		return "", errors.New("参考图无效")
	}
	ext := ".png"
	switch parts[0] {
	case "data:image/png;base64":
	case "data:image/jpeg;base64":
		ext = ".jpg"
	case "data:image/webp;base64":
		ext = ".webp"
	default:
		return "", errors.New("参考图不是 PNG、JPEG 或 WebP")
	}
	raw, e := base64.StdEncoding.DecodeString(parts[1])
	if e != nil || len(raw) == 0 {
		return "", errors.New("参考图数据无法解码")
	}
	return postLocalMedia(ctx, raw, ext)
}
func postLocalMedia(ctx context.Context, raw []byte, ext string) (string, error) {
	id := make([]byte, 12)
	if _, e := rand.Read(id); e != nil {
		return "", e
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	f, e := w.CreateFormFile("image", "novelstudio-"+hex.EncodeToString(id)+ext)
	if e == nil {
		_, e = f.Write(raw)
	}
	if e != nil {
		return "", e
	}
	if e = w.WriteField("type", "input"); e != nil {
		return "", e
	}
	if e = w.Close(); e != nil {
		return "", e
	}
	resp, e := localRequest(ctx, "POST", targetComfy(ctx)+"/upload/image", w.FormDataContentType(), &body)
	if e != nil {
		return "", e
	}
	defer resp.Body.Close()
	var result struct {
		Name      string `json:"name"`
		Subfolder string `json:"subfolder"`
	}
	if e = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); e != nil || result.Name == "" {
		return "", errors.New("ComfyUI 没有返回可用的媒体文件名")
	}
	if result.Subfolder != "" {
		return strings.TrimSuffix(result.Subfolder, "/") + "/" + result.Name, nil
	}
	return result.Name, nil
}

func readGraph(b []byte) (map[string]comfyNode, error) {
	var graph map[string]comfyNode
	if json.Unmarshal(b, &graph) != nil || len(graph) == 0 || len(graph) > 1200 {
		return nil, errors.New("请导入 ComfyUI API 格式 JSON，不是普通画布文件")
	}
	for _, n := range graph {
		if n.Class == "" || n.Inputs == nil {
			return nil, errors.New("工作流必须是 ComfyUI API 格式")
		}
		class := strings.ToLower(n.Class)
		if strings.Contains(class, "api") || strings.Contains(class, "cloud") || strings.Contains(class, "openai") || strings.Contains(class, "kling") || strings.Contains(class, "veo") {
			return nil, fmt.Errorf("拒绝可能调用外部服务的节点 %s；只支持本机模型工作流", n.Class)
		}
	}
	return graph, nil
}
func bindGraph(ctx context.Context, g map[string]comfyNode, p project, i int) error {
	return bindGraphAssets(ctx, g, p, i, "", "")
}
func bindGraphAssets(ctx context.Context, g map[string]comfyNode, p project, i int, scene, tags string) error {
	shot := p.Segments[i]
	var source strings.Builder
	source.WriteString("写实真人电影，不要动画。按原文表现，不增删事件。保持角色外观、声音和场景延续。参考素材按下方标签使用。\n原文：")
	source.WriteString(shot.Text)
	source.WriteString("\n镜头：")
	source.WriteString(shot.Prompt)
	for j, r := range p.Roles {
		fmt.Fprintf(&source, "\n已确认角色 %d：%s；外观：%s；声线要求：%s。", j+1, r.Name, r.Look, r.Voice)
	}
	promptCount := 0
	refs := make(map[int]string)
	for _, n := range g {
		for k, v := range n.Inputs {
			s, is := v.(string)
			if !is {
				continue
			}
			if s == "{{SHOT_PROMPT}}" {
				promptCount++
				n.Inputs[k] = source.String() + tags
				continue
			}
			if s == "{{SCENE_IMAGE}}" {
				if n.Class != "LoadImage" || k != "image" || scene == "" {
					return errors.New("场景绑定需要本机参考图")
				}
				name, e := postReference(ctx, scene)
				if e != nil {
					return e
				}
				n.Inputs[k] = name
				continue
			}
			m := tokenRole.FindStringSubmatch(s)
			if len(m) == 2 {
				num, _ := strconv.Atoi(m[1])
				if num <= 0 || num > len(p.Roles) || p.Roles[num-1].Reference == "" {
					return fmt.Errorf("工作流需要第 %d 个角色的已确认参考图", num)
				}
				if refs[num] == "" {
					name, e := postReference(ctx, p.Roles[num-1].Reference)
					if e != nil {
						return e
					}
					refs[num] = name
				}
				n.Inputs[k] = refs[num]
			}
		}
	}
	if promptCount != 1 {
		return errors.New("工作流中需要且只允许一个 {{SHOT_PROMPT}} 输入")
	}
	if len(p.Roles) > 0 && len(refs) == 0 {
		return errors.New("存在已确认角色，但工作流未绑定角色参考图；不能按文字重新捏脸")
	}
	for _, line := range shot.Dialogue {
		for j, role := range p.Roles {
			if role.Name == line.Role && refs[j+1] == "" {
				return fmt.Errorf("说话角色 %s 未绑定对应参考图", role.Name)
			}
		}
	}
	return nil
}
func audioBinding(g map[string]comfyNode) (string, error) {
	var id string
	for k, node := range g {
		for input, v := range node.Inputs {
			if text, ok := v.(string); ok && text == "{{DIALOGUE_AUDIO}}" {
				if id != "" || node.Class != "LoadAudio" || input != "audio" {
					return "", errors.New("对白占位符只能出现在一个 LoadAudio 节点的 audio 输入")
				}
				id = k
			}
		}
	}
	if id == "" {
		return "", errors.New("工作流没有绑定 {{DIALOGUE_AUDIO}}；不能用随机声线代替")
	}
	// A sound-only connection into a muxer may reach SaveVideo, but it
	// cannot drive its frames. Trace only visual inputs across the known
	// packing/output nodes; upstream audio conditioning can still contribute.
	// This is a structural prerequisite, not a proof of visual synchronization.
	var followsPicture func(string, map[string]bool) bool
	followsPicture = func(current string, seen map[string]bool) bool {
		if current == id {
			return true
		}
		if seen[current] {
			return false
		}
		seen[current] = true
		node := g[current]
		class := strings.ToLower(node.Class)
		isPacker := class == "createvideo" || strings.Contains(class, "savevideo") || strings.Contains(class, "videocombine")
		for input, raw := range node.Inputs {
			if isPacker {
				switch strings.ToLower(input) {
				case "image", "images", "frames", "video":
				default:
					continue
				}
			}
			ref, ok := raw.([]any)
			if !ok || len(ref) != 2 {
				continue
			}
			up, ok := ref[0].(string)
			if ok && followsPicture(up, seen) {
				return true
			}
		}
		return false
	}
	for k, node := range g {
		class := strings.ToLower(node.Class)
		if (strings.Contains(class, "savevideo") || strings.Contains(class, "videocombine")) && followsPicture(k, map[string]bool{}) {
			return id, nil
		}
	}
	return "", errors.New("对白没有连到生成画面的链路。只在保存时加音轨不能对口型，请让对白进入视频采样或口型节点")
}
func bindAudio(ctx context.Context, g map[string]comfyNode, path string) error {
	id, e := audioBinding(g)
	if e != nil {
		return e
	}
	stat, e := os.Stat(path)
	if e != nil || stat.Size() < 44 || stat.Size() > 30<<20 {
		return errors.New("对白 WAV 文件无效或太大")
	}
	data, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	name, e := postLocalMedia(ctx, data, ".wav")
	if e != nil {
		return e
	}
	g[id].Inputs["audio"] = name
	return nil
}

func returnedVideo(h comfyHistory) (comfyFile, error) {
	var found []comfyFile
	unique := map[string]bool{}
	for _, node := range h.Outputs {
		for _, data := range node {
			var outs []comfyFile
			if json.Unmarshal(data, &outs) != nil {
				continue
			}
			for _, v := range outs {
				ext := strings.ToLower(filepath.Ext(v.Filename))
				k := v.Type + ":" + v.Subfolder + "/" + v.Filename
				if ext == ".mp4" && (v.Type == "output" || v.Type == "temp") && !unique[k] {
					found = append(found, v)
					unique[k] = true
				}
			}
		}
	}
	if len(found) != 1 {
		return comfyFile{}, fmt.Errorf("工作流必须返回且仅返回一个 MP4，实际返回 %d 个", len(found))
	}
	return found[0], nil
}

func executeComfy(ctx context.Context, workflow []byte, p project, i int, temp string, dialogue, scene string, speechSeconds float64) error {
	var graph map[string]comfyNode
	var tags string
	var e error
	if h3Canvas(workflow) {
		graph, tags, e = h3Graph(p, i, scene != "", speechSeconds)
		if e != nil {
			return e
		}
		base, probeErr := locateH3(ctx, graph)
		if probeErr != nil {
			return probeErr
		}
		ctx = context.WithValue(ctx, comfyTargetKey{}, base)
	} else {
		if scene != "" {
			return errors.New("此场景图选项仅适用于原生 H3 R2V 画布")
		}
		graph, e = readGraph(workflow)
		if e != nil {
			return e
		}
		base, probeErr := locateComfy(ctx)
		if probeErr != nil {
			return probeErr
		}
		ctx = context.WithValue(ctx, comfyTargetKey{}, base)
	}
	if dialogue != "" {
		if e = bindAudio(ctx, graph, dialogue); e != nil {
			return e
		}
	}
	if e = bindGraphAssets(ctx, graph, p, i, scene, tags); e != nil {
		return e
	}
	var response struct {
		ID string `json:"prompt_id"`
	}
	if e = localJSON(ctx, "POST", targetComfy(ctx)+"/prompt", map[string]any{"prompt": graph}, &response); e != nil {
		return e
	}
	if !comfyID.MatchString(response.ID) {
		return errors.New("ComfyUI 没有返回有效的生成任务 ID")
	}
	timer := time.NewTicker(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return errors.New("等待本机 ComfyUI 超时，请先检查本机生成队列")
		case <-timer.C:
		}
		var history map[string]comfyHistory
		if e = localJSON(ctx, "GET", targetComfy(ctx)+"/history/"+response.ID, nil, &history); e != nil {
			return e
		}
		result, ok := history[response.ID]
		if !ok {
			continue
		}
		if result.Status.State == "error" {
			return fmt.Errorf("ComfyUI 生成失败：%s", tail(fmt.Sprint(result.Status.Messages), 850))
		}
		if !result.Status.Complete {
			continue
		}
		f, e := returnedVideo(result)
		if e != nil {
			return e
		}
		query := url.Values{"filename": {f.Filename}, "subfolder": {f.Subfolder}, "type": {f.Type}}
		resp, e := localRequest(ctx, "GET", targetComfy(ctx)+"/view?"+query.Encode(), "", nil)
		if e != nil {
			return e
		}
		defer resp.Body.Close()
		dest, e := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			return e
		}
		n, e := io.Copy(dest, io.LimitReader(resp.Body, shotCap+1))
		c := dest.Close()
		if e != nil || c != nil || n == 0 || n > shotCap {
			return errors.New("生成的视频为空、超过限制或下载失败")
		}
		return nil
	}
}
