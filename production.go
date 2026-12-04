package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type mediaInfo struct {
	Width         int     `json:"width"`
	Height        int     `json:"height"`
	Video         string  `json:"videoCodec"`
	Audio         string  `json:"audioCodec"`
	Duration      float64 `json:"seconds"`
	VideoDuration float64 `json:"videoSeconds"`
	AudioDuration float64 `json:"audioSeconds"`
}
type receipt struct {
	Digest      string    `json:"digest"`
	Plan        string    `json:"plan"`
	VoiceDigest string    `json:"voiceDigest,omitempty"`
	Media       mediaInfo `json:"media"`
	Accepted    bool      `json:"accepted"`
}

const shotCap = 250 << 20
const musicCap = 30 << 20

func tool(p string) string {
	if exe, e := os.Executable(); e == nil {
		n := p
		if strings.HasSuffix(strings.ToLower(exe), ".exe") {
			n += ".exe"
		}
		x := filepath.Join(filepath.Dir(exe), n)
		if info, e := os.Stat(x); e == nil && info.Mode().IsRegular() {
			return x
		}
	}
	return p
}

func runMedia(ctx context.Context, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, tool(name), args...)
	hideConsole(c)
	out, e := c.CombinedOutput()
	if e != nil {
		if errors.Is(e, exec.ErrNotFound) {
			return nil, fmt.Errorf("找不到 %s。请配置 FFmpeg 和 FFprobe 后再试", name)
		}
		if ctx.Err() != nil {
			return nil, errors.New("媒体检查或处理超时")
		}
		return nil, fmt.Errorf("%s 处理失败：%s", name, tail(string(out), 1600))
	}
	return out, nil
}

func tail(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		r = r[len(r)-n:]
	}
	return string(r)
}
func seconds(s string) float64 {
	v, e := strconv.ParseFloat(s, 64)
	if e != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func probe(ctx context.Context, path string) (mediaInfo, error) {
	var ret mediaInfo
	out, e := runMedia(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-f", "mov", "-show_entries", "stream=codec_type,codec_name,width,height,duration:stream_disposition=attached_pic:format=duration,format_name", "-of", "json", path)
	if e != nil {
		return ret, e
	}
	var data struct {
		Streams []struct {
			Type        string `json:"codec_type"`
			Name        string `json:"codec_name"`
			Duration    string `json:"duration"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Disposition struct {
				Still int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if e = json.Unmarshal(out, &data); e != nil {
		return ret, e
	}
	for _, s := range data.Streams {
		if s.Type == "video" && s.Disposition.Still == 0 && ret.Video == "" {
			ret.Width, ret.Height, ret.Video, ret.VideoDuration = s.Width, s.Height, s.Name, seconds(s.Duration)
		}
		if s.Type == "audio" && ret.Audio == "" {
			ret.Audio, ret.AudioDuration = s.Name, seconds(s.Duration)
		}
	}
	ret.Duration = seconds(data.Format.Duration)
	switch {
	case ret.Video == "" || ret.VideoDuration <= 0:
		return ret, errors.New("没有可用的视频流")
	case min(ret.Width, ret.Height) < 720 || max(ret.Width, ret.Height) < 1280:
		return ret, fmt.Errorf("拒绝 %d×%d：源镜头未达到 720p 规格，不用放大冒充", ret.Width, ret.Height)
	case ret.Audio == "" || ret.AudioDuration <= 0:
		return ret, errors.New("没有可用音轨")
	case math.Abs(ret.VideoDuration-ret.AudioDuration) > 0.2:
		return ret, errors.New("音频和画面时长相差超过 0.20 秒")
	case ret.Duration <= 0 || math.Abs(ret.Duration-ret.VideoDuration) > 0.3:
		return ret, errors.New("容器时间戳异常")
	}
	return ret, nil
}

var maxVolumeRE = regexp.MustCompile(`max_volume:\s+(-?(?:[0-9]+(?:\.[0-9]+)?|inf)) dB`)

func audible(ctx context.Context, path string) error {
	// Decode both tracks to reject malformed or truncated media, not just bad headers.
	out, e := runMedia(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-xerror", "-protocol_whitelist", "file", "-f", "mov", "-i", path, "-map", "0:V:0", "-map", "0:a:0", "-af", "volumedetect", "-f", "null", "-")
	if e != nil {
		return e
	}
	m := maxVolumeRE.FindSubmatch(out)
	if len(m) != 2 {
		return errors.New("没有检测到可测量的音轨")
	}
	v, e := strconv.ParseFloat(string(m[1]), 64)
	if e != nil || v < -50 {
		return errors.New("音轨接近静音，不能通过")
	}
	return nil
}

func hashFile(p string) (string, error) {
	f, e := os.Open(p)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	if _, e = io.Copy(h, f); e != nil {
		return "", e
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func mediaKey(p project) string {
	boundaries := make([]string, len(p.Segments))
	for i, s := range p.Segments {
		boundaries[i] = s.Text
	}
	b, _ := json.Marshal(struct {
		Source   string
		Roles    []role
		Chapters []string
	}{p.Source, p.Roles, boundaries})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func planKey(p project, i int) string {
	b, _ := json.Marshal(struct {
		Prompt   string
		Text     string
		Dialogue []speechLine `json:",omitempty"`
	}{p.Segments[i].Prompt, p.Segments[i].Text, p.Segments[i].Dialogue})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func currentReceipt(p project, i int, meta string) receipt {
	v := getReceipt(meta)
	if v.Plan != planKey(p, i) {
		return receipt{}
	}
	return v
}

func mediaPaths(root string, i int) (string, string) {
	name := fmt.Sprintf("shot-%06d", i+1)
	return filepath.Join(root, name+".mp4"), filepath.Join(root, name+".json")
}
func getReceipt(meta string) receipt {
	var v receipt
	b, e := os.ReadFile(meta)
	if e == nil {
		_ = json.Unmarshal(b, &v)
	}
	return v
}
func readProject(path string) (project, error) {
	var p project
	b, e := os.ReadFile(path)
	if e != nil {
		return p, errors.New("请先保存当前项目")
	}
	if e = json.Unmarshal(b, &p); e != nil {
		return p, e
	}
	return p, check(p)
}

func stageVideo(w http.ResponseWriter, r *http.Request, path string, n int64) error {
	f, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	count, e := io.Copy(f, http.MaxBytesReader(w, r.Body, n))
	closeErr := f.Close()
	if e != nil || count == 0 {
		return errors.New("文件为空、太大或读取失败")
	}
	return closeErr
}

func verified(p project, i int, path, meta string) (receipt, error) {
	v := currentReceipt(p, i, meta)
	if v.Digest == "" {
		return v, errors.New("这一镜尚未通过技术检测")
	}
	if len(p.Segments[i].Dialogue) > 0 {
		_, speech, e := readSpeech(p, i, filepath.Dir(path))
		if e != nil || !speech.Approved || speech.Digest != v.VoiceDigest {
			return v, errors.New("画面与已批准的对白版本不匹配")
		}
	}
	d, e := hashFile(path)
	if e != nil || d != v.Digest {
		return v, errors.New("镜头文件不存在或已改变，请重新检测")
	}
	return v, nil
}

type reviewer struct{ Original, Identity, Motion, Lips, Sound bool }

func (v reviewer) okay() bool { return v.Original && v.Identity && v.Motion && v.Lips && v.Sound }

func concatMovie(ctx context.Context, root string, project project, music string) (string, mediaInfo, error) {
	var none mediaInfo
	var list []string
	orientation := ""
	for i := 0; i < len(project.Segments); i++ {
		path, meta := mediaPaths(root, i)
		rec, e := verified(project, i, path, meta)
		if e != nil || !rec.Accepted {
			return "", none, fmt.Errorf("第 %d 镜尚未通过成片验收", i+1)
		}
		current := "landscape"
		if rec.Media.Height > rec.Media.Width {
			current = "portrait"
		}
		if orientation != "" && orientation != current {
			return "", none, errors.New("同一段落的镜头画幅方向不一致")
		}
		orientation = current
		// Equal, delivery-safe format for concatenation; validate source before resizing.
		width, height := "1280", "720"
		if current == "portrait" {
			width, height = height, width
		}
		norm := filepath.Join(root, fmt.Sprintf("normalized-%06d.mov", i+1))
		scale := "scale=" + width + ":" + height + ":force_original_aspect_ratio=decrease,pad=" + width + ":" + height + ":(ow-iw)/2:(oh-ih)/2,setsar=1,fps=24"
		_, e = runMedia(ctx, "ffmpeg", "-y", "-xerror", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file", "-f", "mov", "-i", path, "-map", "0:V:0", "-map", "0:a:0", "-vf", scale, "-af", "asetpts=PTS-STARTPTS,apad", "-t", strconv.FormatFloat(rec.Media.VideoDuration, 'f', 6, 64), "-c:v", "libx264", "-preset", "veryfast", "-crf", "19", "-bf", "0", "-pix_fmt", "yuv420p", "-c:a", "pcm_s16le", "-ar", "48000", "-ac", "2", norm)
		if e != nil {
			return "", none, e
		}
		if _, e = probe(ctx, norm); e != nil {
			return "", none, fmt.Errorf("第 %d 镜合成中间文件：%w", i+1, e)
		}
		list = append(list, "file "+filepath.Base(norm))
	}
	listPath := filepath.Join(root, "concat.txt")
	if e := os.WriteFile(listPath, []byte(strings.Join(list, "\n")+"\n"), 0600); e != nil {
		return "", none, e
	}
	plain := filepath.Join(root, "assembled.mp4")
	out := filepath.Join(root, "final.mp4")
	_, e := runMedia(ctx, "ffmpeg", "-y", "-xerror", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file", "-f", "concat", "-safe", "1", "-i", listPath, "-map", "0:v:0", "-map", "0:a:0", "-c:v", "copy", "-c:a", "aac", "-ar", "48000", "-ac", "2", "-movflags", "+faststart", plain)
	if e != nil {
		return "", none, e
	}
	candidate := plain
	if music != "" {
		plainInfo, e := probe(ctx, plain)
		if e != nil {
			return "", none, e
		}
		candidate = filepath.Join(root, "mixed.mp4")
		filters := "[0:a]aresample=48000,asplit=2[voice][key];[1:a]aresample=48000,volume=0.19[bed];[bed][key]sidechaincompress=threshold=0.025:ratio=6:attack=10:release=240[duck];[voice][duck]amix=inputs=2:duration=first:normalize=0,alimiter=limit=0.95[a]"
		_, e = runMedia(ctx, "ffmpeg", "-y", "-xerror", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file", "-f", "mov", "-i", plain, "-stream_loop", "-1", "-protocol_whitelist", "file", "-i", music, "-filter_complex", filters, "-map", "0:v:0", "-map", "[a]", "-c:v", "copy", "-c:a", "aac", "-ar", "48000", "-ac", "2", "-t", strconv.FormatFloat(plainInfo.Duration, 'f', 6, 64), "-movflags", "+faststart", candidate)
		if e != nil {
			return "", none, e
		}
	}
	info, e := probe(ctx, candidate)
	if e == nil {
		e = audible(ctx, candidate)
	}
	if e != nil {
		return "", none, e
	}
	if info.Video != "h264" || info.Audio != "aac" {
		return "", none, errors.New("最终交付格式不是 H.264 + AAC")
	}
	if e = os.Rename(candidate, out); e != nil {
		return "", none, e
	}
	return out, info, nil
}

func serveProduction(w http.ResponseWriter, r *http.Request, projectPath, action string) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(e error) { http.Error(w, e.Error(), 400) }
	if action == "open-voices" {
		openVoiceDirectory(w, r, projectPath)
		return
	}
	p, e := readProject(projectPath)
	if e != nil {
		fail(e)
		return
	}
	if action == "analyze" {
		analyzeProduction(w, r, p)
		return
	}
	if action == "seal-voices" {
		sealVoices(w, r, p, projectPath)
		return
	}
	if !p.RolesApproved || len(p.Segments) == 0 {
		fail(errors.New("请先保存原文并确认角色"))
		return
	}
	n := len(p.Segments)
	root := filepath.Join(filepath.Dir(projectPath), "media", mediaKey(p))
	if e = os.MkdirAll(root, 0700); e != nil {
		fail(e)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Minute)
	defer cancel()
	if action == "status" && r.Method == "GET" {
		values := make([]receipt, n)
		for i := range values {
			_, meta := mediaPaths(root, i)
			values[i] = currentReceipt(p, i, meta)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(values)
		return
	}
	if action == "final" {
		for i := 0; i < n; i++ {
			src, meta := mediaPaths(root, i)
			item, e := verified(p, i, src, meta)
			if !p.Segments[i].Reviewed || e != nil || !item.Accepted {
				fail(fmt.Errorf("第 %d 镜未通过成片验收，不允许导出", i+1))
				return
			}
		}
		if r.Method == "GET" {
			path := filepath.Join(root, "final.mp4")
			if _, e := os.Stat(path); e != nil {
				fail(errors.New("还没有通过制作检查的成片"))
				return
			}
			w.Header().Set("Content-Disposition", `attachment; filename="NovelStudio-Final.mp4"`)
			http.ServeFile(w, r, path)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		if n > 200 {
			fail(errors.New("单次交付最多 200 镜，请分段制作；不会自动删段"))
			return
		}
		if r.ContentLength > musicCap {
			fail(errors.New("背景音乐文件不能超过 30 MiB"))
			return
		}
		var music string
		if r.ContentLength != 0 {
			format := r.Header.Get("X-Studio-Music")
			if format != "wav" && format != "mp3" && format != "flac" {
				fail(errors.New("背景音乐支持 WAV、MP3、FLAC"))
				return
			}
			music = filepath.Join(root, "background."+format)
			defer os.Remove(music)
			if e = stageVideo(w, r, music, musicCap); e != nil {
				fail(e)
				return
			}
		}
		_, info, e := concatMovie(ctx, root, p, music)
		if e != nil {
			fail(e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(info)
		return
	}
	i, e := strconv.Atoi(r.URL.Query().Get("shot"))
	if e != nil || i < 0 || i >= n {
		fail(errors.New("无效镜头"))
		return
	}
	video, meta := mediaPaths(root, i)
	if action == "preview" && r.Method == "GET" {
		if _, e := verified(p, i, video, meta); e != nil {
			fail(e)
			return
		}
		http.ServeFile(w, r, video)
		return
	}
	if !p.Segments[i].Reviewed {
		fail(errors.New("请先通过这一镜的分镜方案"))
		return
	}
	for j := 0; j < i; j++ {
		prev, preMeta := mediaPaths(root, j)
		ok, e := verified(p, j, prev, preMeta)
		if e != nil || !ok.Accepted {
			fail(fmt.Errorf("第 %d 镜未验收，不能继续", j+1))
			return
		}
	}
	if strings.HasPrefix(action, "dialogue") {
		speechCtx, stop := dialogueContext(ctx)
		defer stop()
		serveSpeech(speechCtx, w, r, p, i, projectPath, root, action)
		return
	}
	switch {
	case (action == "upload" || action == "render") && r.Method == "POST":
		if currentReceipt(p, i, meta).Accepted {
			fail(errors.New("此镜已通过；请先撤回验收，再替换"))
			return
		}
		var dialogue string
		var speech speechReceipt
		if len(p.Segments[i].Dialogue) > 0 {
			dialogue, speech, e = readSpeech(p, i, root)
			if e != nil || !speech.Approved {
				fail(errors.New("请先生成并试听批准对应角色的对白"))
				return
			}
		}
		temp := filepath.Join(root, fmt.Sprintf("incoming-%06d.mp4", i+1))
		defer os.Remove(temp)
		if action == "upload" {
			e = stageVideo(w, r, temp, shotCap)
		} else {
			e = renderLocal(ctx, r, p, i, temp, dialogue, speech.Seconds)
		}
		if e != nil {
			fail(e)
			return
		}
		if dialogue != "" {
			if e = muxApprovedSpeech(ctx, temp, dialogue, speech.Seconds); e != nil {
				fail(e)
				return
			}
		}
		result, e := probe(ctx, temp)
		if e == nil {
			e = audible(ctx, temp)
		}
		if e != nil {
			fail(e)
			return
		}
		h, e := hashFile(temp)
		if e != nil {
			fail(e)
			return
		}
		if e = os.Rename(temp, video); e != nil {
			fail(e)
			return
		}
		data, _ := json.Marshal(receipt{Digest: h, Media: result, Plan: planKey(p, i), VoiceDigest: speech.Digest})
		if e = save(meta, data); e != nil {
			fail(e)
			return
		}
		_ = os.Remove(filepath.Join(root, "final.mp4"))
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	case action == "accept" && r.Method == "POST":
		var checks reviewer
		b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if e != nil || json.Unmarshal(b, &checks) != nil || !checks.okay() {
			fail(errors.New("请看完成片并逐项确认人物、动作、口型、声音及原著呈现"))
			return
		}
		item, e := verified(p, i, video, meta)
		if e != nil {
			fail(e)
			return
		}
		item.Accepted = true
		data, _ := json.Marshal(item)
		if e = save(meta, data); e != nil {
			fail(e)
			return
		}
		w.WriteHeader(204)
	case action == "unaccept" && r.Method == "POST":
		for j := i; j < n; j++ {
			_, m := mediaPaths(root, j)
			item := getReceipt(m)
			if item.Accepted {
				item.Accepted = false
				b, _ := json.Marshal(item)
				if e = save(m, b); e != nil {
					fail(e)
					return
				}
			}
		}
		_ = os.Remove(filepath.Join(root, "final.mp4"))
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

func renderLocal(ctx context.Context, r *http.Request, p project, i int, temp string, dialogue string, speechSeconds float64) error {
	ctx, err := comfyWithPort(ctx, r.Header.Get("X-Studio-Comfy-Port"))
	if err != nil {
		return err
	}
	limit := int64(2 << 20)
	envelope := r.Header.Get("X-Studio-Workflow") == "scene"
	if envelope {
		limit = 4 << 20
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if e != nil || int64(len(b)) > limit {
		return errors.New("工作流或场景图超过大小限制")
	}
	var scene string
	if envelope {
		var payload struct {
			Workflow json.RawMessage
			Scene    string
		}
		if e = json.Unmarshal(b, &payload); e != nil || len(payload.Workflow) > 2<<20 || len(payload.Scene) > 1900000 {
			return errors.New("工作流或场景图格式不正确")
		}
		b, scene = payload.Workflow, payload.Scene
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return errors.New("请选择 H3 R2V 画布或本机 API 工作流")
	}
	return executeComfy(ctx, b, p, i, temp, dialogue, scene, speechSeconds)
}
