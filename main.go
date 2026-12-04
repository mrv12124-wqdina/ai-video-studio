package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed index.html
var index []byte

const maxProject = 16 << 20

type project struct {
	Version       int       `json:"version"`
	Title         string    `json:"title"`
	Source        string    `json:"source"`
	Segments      []segment `json:"segments"`
	Roles         []role    `json:"roles"`
	RolesApproved bool      `json:"rolesApproved"`
}
type segment struct {
	Text     string       `json:"text"`
	Prompt   string       `json:"prompt"`
	Reviewed bool         `json:"reviewed"`
	Dialogue []speechLine `json:"dialogue,omitempty"`
}
type role struct {
	Name         string `json:"name"`
	Look         string `json:"look"`
	Voice        string `json:"voice"`
	Reference    string `json:"reference"`
	VoiceModel   string `json:"voiceModel,omitempty"`
	VoiceSpeaker int    `json:"voiceSpeaker,omitempty"`
	VoiceSeal    string `json:"voiceSeal,omitempty"`
}

func check(p project) error {
	if p.Version != 1 || len(p.Source) > 4<<20 || len(p.Segments) > 20000 || len(p.Roles) > 300 || len(p.Title) > 512 {
		return errors.New("项目格式、文本大小或条目数超出限制")
	}
	var assembled strings.Builder
	unreviewed := false
	for _, s := range p.Segments {
		if s.Text == "" || len(s.Prompt) > 32768 {
			return errors.New("分镜文字或提示词无效")
		}
		assembled.WriteString(s.Text)
		if s.Reviewed && (unreviewed || !p.RolesApproved) {
			return errors.New("请先确认角色，再按原文顺序审阅")
		}
		if !s.Reviewed {
			unreviewed = true
		}
	}
	if assembled.String() != p.Source {
		return errors.New("原文覆盖校验失败：分段有遗漏或改动")
	}
	roleMap := map[string]role{}
	for _, v := range p.Roles {
		if len(v.Name) > 160 || len(v.Look) > 8192 || len(v.Voice) > 8192 || len(v.Reference) > 2<<20 {
			return errors.New("角色信息或参考图过大")
		}
		if p.RolesApproved && strings.TrimSpace(v.Name) == "" {
			return errors.New("请填写全部角色名")
		}
		if v.Name != "" {
			if _, found := roleMap[v.Name]; found {
				return errors.New("角色姓名不能重复")
			}
			roleMap[v.Name] = v
		}
		if v.VoiceModel != "" {
			if !voiceName.MatchString(v.VoiceModel) || v.VoiceSpeaker < 0 || v.VoiceSpeaker > 999 || (p.RolesApproved && !voiceSealRE.MatchString(v.VoiceSeal)) {
				return errors.New("请锁定角色的本机声线文件")
			}
		} else if v.VoiceSeal != "" || v.VoiceSpeaker != 0 {
			return errors.New("声线设定不完整")
		}
		if v.Reference != "" && !strings.HasPrefix(v.Reference, "data:image/png;base64,") && !strings.HasPrefix(v.Reference, "data:image/jpeg;base64,") && !strings.HasPrefix(v.Reference, "data:image/webp;base64,") {
			return errors.New("不支持该参考图格式")
		}
	}
	for _, s := range p.Segments {
		if e := checkDialogue(s, roleMap, p.RolesApproved); e != nil {
			return e
		}
	}
	return nil
}

func save(path string, b []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".project-*.tmp")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(b); e != nil {
		f.Close()
		return e
	}
	if e = f.Sync(); e != nil {
		f.Close()
		return e
	}
	if e = f.Close(); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func handler(host, token, path string) http.Handler {
	var mu sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; media-src 'self'; img-src data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Host != host {
			http.Error(w, "Invalid host", 403)
			return
		}
		if r.URL.Path == "/"+token+"/" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(index)
			return
		}
		base := "/" + token + "/"
		action := strings.TrimPrefix(r.URL.Path, base+"production/")
		production := action != r.URL.Path
		if r.URL.Path != base+"project" && !production {
			http.NotFound(w, r)
			return
		}
		mediaGet := r.Method == http.MethodGet && production && (action == "preview" || action == "final" || action == "dialogue-audio")
		if !mediaGet && subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Studio-Key")), []byte(token)) != 1 {
			http.Error(w, "Forbidden", 403)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if production {
			serveProduction(w, r, path, action)
			return
		}
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			b, e := os.ReadFile(path)
			if errors.Is(e, os.ErrNotExist) {
				w.Write([]byte("null"))
				return
			}
			if e != nil {
				http.Error(w, "读取项目失败", 500)
				return
			}
			w.Write(b)
		case http.MethodPut:
			body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProject))
			if e != nil {
				http.Error(w, "项目包超过 16 MiB 或读取失败", 400)
				return
			}
			var p project
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if dec.Decode(&p) != nil || dec.Decode(new(any)) != io.EOF {
				http.Error(w, "无法读取项目格式", 400)
				return
			}
			if e = check(p); e != nil {
				http.Error(w, e.Error(), 400)
				return
			}
			if e = save(path, body); e != nil {
				http.Error(w, "保存失败："+e.Error(), 500)
				return
			}
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
	})
}

func main() {
	dir, e := os.UserConfigDir()
	if v := os.Getenv("NOVEL_STUDIO_DATA"); v != "" {
		dir = v
		e = nil
	}
	if e != nil {
		log.Fatal(e)
	}
	dir = filepath.Join(dir, "NovelStudio")
	if e = os.MkdirAll(dir, 0700); e != nil {
		log.Fatal(e)
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("Novel Studio 0.3.0-dev")
		return
	}
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		log.Fatal(e)
	}
	b := make([]byte, 24)
	if _, e = rand.Read(b); e != nil {
		log.Fatal(e)
	}
	token := hex.EncodeToString(b)
	u := "http://" + ln.Addr().String() + "/" + token + "/"
	fmt.Println(u)
	if os.Getenv("NOVEL_STUDIO_NO_BROWSER") == "" {
		switch runtime.GOOS {
		case "windows":
			_ = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", u).Start()
		case "darwin":
			_ = exec.Command("open", u).Start()
		default:
			_ = exec.Command("xdg-open", u).Start()
		}
	}
	srv := http.Server{Handler: handler(ln.Addr().String(), token, filepath.Join(dir, "project.json")), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 25 * time.Minute, IdleTimeout: 20 * time.Second}
	log.Fatal(srv.Serve(ln))
}
