package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type speechLine struct {
	Role string `json:"role"`
	Text string `json:"text"`
}
type speechReceipt struct {
	Plan     string  `json:"plan"`
	Digest   string  `json:"digest"`
	Seconds  float64 `json:"seconds"`
	Approved bool    `json:"approved"`
}
type voiceAsset struct {
	Model  string
	Config string
	Seal   string
}

var voiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,100}$`)
var voiceSealRE = regexp.MustCompile(`^[a-f0-9]{64}$`)

func voicesDir(projectPath string) string {
	if v := os.Getenv("NOVEL_STUDIO_VOICES"); v != "" {
		return v
	}
	return filepath.Join(filepath.Dir(projectPath), "voices")
}
func assetFor(dir string, r role) (voiceAsset, error) {
	var a voiceAsset
	if !voiceName.MatchString(r.VoiceModel) || r.VoiceSpeaker < 0 || r.VoiceSpeaker > 999 {
		return a, errors.New("声线模型或说话人编号不合法")
	}
	if filepath.Ext(r.VoiceModel) == ".onnx" {
		r.VoiceModel = strings.TrimSuffix(r.VoiceModel, ".onnx")
	}
	a.Model = filepath.Join(dir, r.VoiceModel+".onnx")
	a.Config = a.Model + ".json"
	for _, path := range []string{a.Model, a.Config} {
		info, e := os.Stat(path)
		if e != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 1<<30 {
			return a, fmt.Errorf("找不到有效声线文件：%s", filepath.Base(path))
		}
	}
	config, e := os.ReadFile(a.Config)
	if e != nil || len(config) > 1<<20 {
		return a, errors.New("Piper 模型配置不可读取")
	}
	var spec struct {
		Speakers int `json:"num_speakers"`
	}
	if e = json.Unmarshal(config, &spec); e != nil || spec.Speakers < 1 || r.VoiceSpeaker >= spec.Speakers {
		return a, fmt.Errorf("Piper 配置不支持说话人编号 %d", r.VoiceSpeaker)
	}
	h, e := hashFile(a.Model)
	if e != nil {
		return a, e
	}
	sealData := fmt.Sprintf("%s:%x:%d", h, sha256.Sum256(config), r.VoiceSpeaker)
	a.Seal = fmt.Sprintf("%x", sha256.Sum256([]byte(sealData)))
	return a, nil
}
func checkDialogue(s segment, roleMap map[string]role, enforceVoice bool) error {
	if len(s.Dialogue) > 20 {
		return errors.New("单镜最多 20 句对白")
	}
	at := 0
	for _, v := range s.Dialogue {
		r, ok := roleMap[v.Role]
		if enforceVoice && (!ok || r.VoiceModel == "") {
			return fmt.Errorf("角色 %q 没有绑定可用声线", v.Role)
		}
		if strings.TrimSpace(v.Text) != v.Text || v.Text == "" || utf8.RuneCountInString(v.Text) > 350 || strings.ContainsAny(v.Text, "\r\n\x00") || strings.Contains(v.Text, "[[") {
			return errors.New("每句对白需是一行 1–350 字原文，不能使用嵌入式发音指令")
		}
		idx := strings.Index(s.Text[at:], v.Text)
		if idx < 0 {
			return errors.New("对白不是本镜原文中的连续文字，或顺序不一致")
		}
		at += idx + len(v.Text)
	}
	return nil
}
func findVoice(p project, name string) (role, bool) {
	for _, v := range p.Roles {
		if v.Name == name {
			return v, true
		}
	}
	return role{}, false
}
func piperCommand(ctx context.Context, dir string, r role, a voiceAsset, file, text string) error {
	exe := os.Getenv("NOVEL_STUDIO_PIPER")
	if exe == "" {
		exe = tool("piper")
	}
	args := []string{"-m", a.Model, "-c", a.Config, "-f", file, "--speaker", strconv.Itoa(r.VoiceSpeaker), "--extra-models-dir", dir}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(text + "\n")
	cmd.Env = append(os.Environ(), "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1")
	hideConsole(cmd)
	out, e := cmd.CombinedOutput()
	if e != nil {
		if errors.Is(e, exec.ErrNotFound) {
			return errors.New("未找到本机 Piper，请先安装 Piper 并放入声线文件")
		}
		if ctx.Err() != nil {
			return errors.New("本机对白生成超时")
		}
		return fmt.Errorf("Piper 配音失败：%s", tail(string(out), 1000))
	}
	return nil
}

func speechPaths(root string, i int) (string, string) {
	stem := fmt.Sprintf("dialogue-%06d", i+1)
	return filepath.Join(root, stem+".wav"), filepath.Join(root, stem+".json")
}
func readSpeech(p project, i int, root string) (string, speechReceipt, error) {
	wav, meta := speechPaths(root, i)
	var rec speechReceipt
	j, e := os.ReadFile(meta)
	if e != nil || json.Unmarshal(j, &rec) != nil || rec.Plan != planKey(p, i) || rec.Digest == "" {
		return "", rec, errors.New("请先生成当前对白并试听")
	}
	h, e := hashFile(wav)
	if e != nil || h != rec.Digest {
		return "", rec, errors.New("对白文件已改变，请重新生成")
	}
	return wav, rec, nil
}

func durationVoice(ctx context.Context, f string) (float64, error) {
	a, e := runMedia(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-f", "wav", "-select_streams", "a:0", "-show_entries", "stream=duration", "-of", "csv=p=0", f)
	if e != nil {
		return 0, e
	}
	n := seconds(strings.TrimSpace(string(a)))
	if n < 0.1 || n > 175 {
		return 0, errors.New("对白音频时长异常")
	}
	levels, e := runMedia(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "info", "-xerror", "-protocol_whitelist", "file", "-f", "wav", "-i", f, "-map", "0:a:0", "-af", "volumedetect", "-f", "null", "-")
	if e != nil {
		return 0, e
	}
	v := maxVolumeRE.FindSubmatch(levels)
	if len(v) != 2 {
		return 0, errors.New("对白不能解码")
	}
	db, e := strconv.ParseFloat(string(v[1]), 64)
	if e != nil || db < -50 {
		return 0, errors.New("Piper 输出近乎静音，不予采用")
	}
	return n, nil
}

func generateSpeech(ctx context.Context, p project, i int, dir, root string) (speechReceipt, error) {
	var out speechReceipt
	if len(p.Segments[i].Dialogue) == 0 {
		return out, errors.New("本镜没有对白。先从当前镜头原文填写台词")
	}
	tmp, e := os.MkdirTemp(root, ".voice-")
	if e != nil {
		return out, e
	}
	defer os.RemoveAll(tmp)
	gap := filepath.Join(tmp, "gap.wav")
	specs := []string{}
	used := map[string]voiceAsset{}
	for j, line := range p.Segments[i].Dialogue {
		r, ok := findVoice(p, line.Role)
		if !ok {
			return out, errors.New("没有确认的配音角色")
		}
		a, seen := used[r.Name]
		if !seen {
			a, e = assetFor(dir, r)
			if e != nil {
				return out, e
			}
			if a.Seal != r.VoiceSeal {
				return out, fmt.Errorf("角色 %s 的声线文件与作者确认时不一致", r.Name)
			}
			used[r.Name] = a
		}
		raw := filepath.Join(tmp, fmt.Sprintf("raw-%02d.wav", j))
		if e = piperCommand(ctx, dir, r, a, raw, line.Text); e != nil {
			return out, e
		}
		base := fmt.Sprintf("voice-%02d.wav", j)
		norm := filepath.Join(tmp, base)
		_, e = runMedia(ctx, "ffmpeg", "-y", "-loglevel", "error", "-nostdin", "-xerror", "-protocol_whitelist", "file", "-f", "wav", "-i", raw, "-c:a", "pcm_s16le", "-ar", "48000", "-ac", "1", norm)
		if e != nil {
			return out, e
		}
		if _, e = durationVoice(ctx, norm); e != nil {
			return out, e
		}
		if j > 0 {
			specs = append(specs, "file gap.wav")
		}
		specs = append(specs, "file "+base)
	}
	if len(specs) > 1 {
		_, e = runMedia(ctx, "ffmpeg", "-y", "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=mono:d=0.25", "-c:a", "pcm_s16le", gap)
		if e != nil {
			return out, e
		}
	}
	list := filepath.Join(tmp, "list.txt")
	if e = os.WriteFile(list, []byte(strings.Join(specs, "\n")+"\n"), 0600); e != nil {
		return out, e
	}
	mixed := filepath.Join(tmp, "spoken.wav")
	_, e = runMedia(ctx, "ffmpeg", "-y", "-nostdin", "-loglevel", "error", "-protocol_whitelist", "file", "-f", "concat", "-safe", "1", "-i", list, "-c:a", "pcm_s16le", mixed)
	if e != nil {
		return out, e
	}
	n, e := durationVoice(ctx, mixed)
	if e != nil {
		return out, e
	}
	hash, e := hashFile(mixed)
	if e != nil {
		return out, e
	}
	out = speechReceipt{Plan: planKey(p, i), Digest: hash, Seconds: n}
	wav, meta := speechPaths(root, i)
	if e = os.Rename(mixed, wav); e != nil {
		return out, e
	}
	data, _ := json.Marshal(out)
	if e = save(meta, data); e != nil {
		return out, e
	}
	return out, nil
}

func sealVoices(w http.ResponseWriter, r *http.Request, p project, path string) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	if p.RolesApproved {
		http.Error(w, "角色声线已确认，不重新绑定", 400)
		return
	}
	j, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
	if e != nil || string(j) != "{}" {
		http.Error(w, "无效请求", 400)
		return
	}
	seals := map[string]string{}
	for _, v := range p.Roles {
		if v.VoiceModel == "" {
			continue
		}
		a, e := assetFor(voicesDir(path), v)
		if e != nil {
			http.Error(w, e.Error(), 400)
			return
		}
		seals[v.Name] = a.Seal
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(seals)
}

func serveSpeech(ctx context.Context, w http.ResponseWriter, r *http.Request, p project, i int, path, root, action string) {
	fail := func(e error) { http.Error(w, e.Error(), 400) }
	switch {
	case action == "dialogue-audio" && r.Method == "GET":
		f, _, e := readSpeech(p, i, root)
		if e != nil {
			fail(e)
			return
		}
		http.ServeFile(w, r, f)
	case action == "dialogue-status" && r.Method == "GET":
		_, rec, e := readSpeech(p, i, root)
		if e != nil {
			fail(e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(rec)
	case action == "dialogue" && r.Method == "POST":
		_, meta := mediaPaths(root, i)
		if item := currentReceipt(p, i, meta); item.Digest != "" {
			fail(errors.New("此镜已有待审或已验收的视频，先撤回或更改对白才可重新配音"))
			return
		}
		ret, e := generateSpeech(ctx, p, i, voicesDir(path), root)
		if e != nil {
			fail(e)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ret)
	case action == "dialogue-approve" && r.Method == "POST":
		_, rec, e := readSpeech(p, i, root)
		if e != nil {
			fail(e)
			return
		}
		var req struct {
			Digest string `json:"digest"`
		}
		data, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 1024))
		if e != nil || json.Unmarshal(data, &req) != nil || req.Digest != rec.Digest {
			fail(errors.New("试听的对白与当前文件不同，请重新试听"))
			return
		}
		rec.Approved = true
		_, meta := speechPaths(root, i)
		b, _ := json.Marshal(rec)
		if e = save(meta, b); e != nil {
			fail(e)
			return
		}
		w.WriteHeader(204)
	default:
		w.WriteHeader(405)
	}
}

// The lip workflow receives and the final soundtrack uses the same approved recording.
func muxApprovedSpeech(ctx context.Context, clip, speech string, speechDuration float64) error {
	out, e := runMedia(ctx, "ffprobe", "-v", "error", "-protocol_whitelist", "file", "-f", "mov", "-select_streams", "V:0", "-show_entries", "stream=duration,width,height", "-of", "json", clip)
	if e != nil {
		return e
	}
	var info struct {
		Streams []struct {
			Length string `json:"duration"`
			Width  int
			Height int
		}
	}
	if e = json.Unmarshal(out, &info); e != nil || len(info.Streams) != 1 {
		return errors.New("口型工作流未输出单一视频")
	}
	v := info.Streams[0]
	if min(v.Width, v.Height) < 720 || max(v.Width, v.Height) < 1280 {
		return errors.New("口型工作流输出未达到原始 720p 门槛")
	}
	secondsVideo := seconds(v.Length)
	if secondsVideo+0.00001 < speechDuration {
		return errors.New("视频短于批准的对白，拒绝截断台词")
	}
	tmp, e := os.CreateTemp(filepath.Dir(clip), "sync-*.mp4")
	if e != nil {
		return e
	}
	tmp.Close()
	temp := tmp.Name()
	defer os.Remove(temp)
	_, e = runMedia(ctx, "ffmpeg", "-y", "-nostdin", "-xerror", "-loglevel", "error", "-protocol_whitelist", "file", "-f", "mov", "-i", clip, "-protocol_whitelist", "file", "-f", "wav", "-i", speech, "-map", "0:V:0", "-map", "1:a:0", "-c:v", "copy", "-af", "apad", "-c:a", "aac", "-ar", "48000", "-ac", "2", "-t", strconv.FormatFloat(secondsVideo, 'f', 6, 64), "-movflags", "+faststart", temp)
	if e != nil {
		return e
	}
	return os.Rename(temp, clip)
}

func dialogueContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 8*time.Minute)
}

func openVoiceDirectory(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	dir := voicesDir(path)
	if e := os.MkdirAll(dir, 0700); e != nil {
		http.Error(w, e.Error(), 400)
		return
	}
	var c *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		c = exec.Command("explorer.exe", dir)
	case "darwin":
		c = exec.Command("open", dir)
	default:
		c = exec.Command("xdg-open", dir)
	}
	if e := c.Start(); e != nil {
		http.Error(w, "无法打开声线目录："+e.Error(), 400)
		return
	}
	go func() { _ = c.Wait() }()
	w.WriteHeader(204)
}
