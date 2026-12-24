// lansend - 局域网投递（聊天框式）
// 编译（项目根目录）: go build -trimpath -ldflags "-s -w" -o dist\lansend.exe .\lansend
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Item struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	UID     string `json:"uid,omitempty"` // 发送方设备标识，用于气泡左右分栏
	Dev     string `json:"dev,omitempty"` // 发送方设备名，气泡上直接显示
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Time    int64  `json:"time"`
	Kind    string `json:"kind"` // file | text
	Content string `json:"content,omitempty"`
	CID     string `json:"cid,omitempty"` // 客户端消息 ID，用于离线重试去重
}

type Store struct {
	mu    sync.Mutex
	dir   string
	meta  string
	items []Item
}

func randHex(n int) string {
	const hexDigits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = hexDigits[rand.IntN(16)]
	}
	return string(b)
}

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, meta: filepath.Join(dir, "meta.json")}
	if b, err := os.ReadFile(s.meta); err == nil {
		if err := json.Unmarshal(b, &s.items); err != nil {
			log.Printf("meta.json 损坏（%v），已改名为 meta.json.bad，本次以空列表启动", err)
			os.Rename(s.meta, s.meta+".bad")
			s.items = nil
		}
	}
	return s, nil
}

func (s *Store) save() {
	b, err := json.Marshal(s.items)
	if err != nil {
		log.Printf("保存列表失败: %v", err)
		return
	}
	tmp := s.meta + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		log.Printf("保存列表失败: %v", err)
		return
	}
	if err := os.Rename(tmp, s.meta); err != nil {
		log.Printf("保存列表失败: %v", err)
	}
}

// nextCodeLocked 生成一个当前没被占用的 6 位编号（调用方需持有 s.mu）
func (s *Store) nextCodeLocked() string {
	n := time.Now().UnixNano() % 1000000
	for i := int64(0); i < 1000000; i++ {
		code := fmt.Sprintf("%06d", (n+i)%1000000)
		taken := false
		for _, it := range s.items {
			if it.Code == code {
				taken = true
				break
			}
		}
		if !taken {
			return code
		}
	}
	return fmt.Sprintf("%06d", n)
}

func (s *Store) Add(id, name string, size int64, kind, content, uid, dev, cid string) Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cid != "" {
		for _, it := range s.items {
			if it.CID == cid {
				return it
			}
		}
	}
	it := Item{
		ID: id, Code: s.nextCodeLocked(), UID: uid, Dev: dev,
		Name: name, Size: size, Time: time.Now().Unix(), Kind: kind, Content: content, CID: cid,
	}
	s.items = append(s.items, it)
	s.save()
	return it
}

func (s *Store) GetByCID(cid string) (Item, bool) {
	if cid == "" {
		return Item{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.CID == cid {
			return it, true
		}
	}
	return Item{}, false
}

func (s *Store) List() []Item {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Item, len(s.items))
	copy(out, s.items)
	sort.Slice(out, func(i, j int) bool { return out[i].Time < out[j].Time })
	return out
}

// findLocked 先按完整 ID 精确匹配，再按 6 位编号匹配（调用方需持有 s.mu）
func (s *Store) findLocked(id string) int {
	for i, it := range s.items {
		if it.ID == id {
			return i
		}
	}
	for i, it := range s.items {
		if it.Code == id {
			return i
		}
	}
	return -1
}

func (s *Store) Get(id string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.findLocked(id); i >= 0 {
		return s.items[i], true
	}
	return Item{}, false
}

func (s *Store) Del(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.findLocked(id)
	if i < 0 {
		return false
	}
	os.Remove(filepath.Join(s.dir, s.items[i].ID))
	s.items = append(s.items[:i], s.items[i+1:]...)
	s.save()
	return true
}

func (s *Store) Cleanup(maxAge time.Duration) int {
	if maxAge <= 0 {
		return 0
	}
	cut := time.Now().Add(-maxAge).Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]Item, 0, len(s.items))
	n := 0
	for _, it := range s.items {
		if it.Time < cut {
			os.Remove(filepath.Join(s.dir, it.ID))
			n++
			continue
		}
		kept = append(kept, it)
	}
	s.items = kept
	if n > 0 {
		s.save()
	}
	return n
}

// ---------- 背景设置：全局一份，所有设备共用 ----------

type bgSettings struct {
	Type       string `json:"type"`  // preset | item | url
	Value      string `json:"value"` // 预设名 / 条目 id / 图片地址
	Kind       string `json:"kind"`  // image | video
	Fit        string `json:"fit"`   // cover | contain
	Blur       int    `json:"blur"`
	Scrim      int    `json:"scrim"`
	BubbleA    int    `json:"bubbleA"`    // 气泡不透明度 0-100
	BubbleB    int    `json:"bubbleB"`    // 气泡模糊 0-20
	HeaderA    int    `json:"headerA"`    // 顶栏底色深浅 10-100
	ComposerA  int    `json:"composerA"`  // 输入框底色深浅 10-100
	EdgeBlur   int    `json:"edgeBlur"`   // 两侧模糊 0-40
	Snow       int    `json:"snow"`       // 下雪密度 0-100，0 关闭
	Theme      string `json:"theme"`      // auto | amber | sky | moss | violet | rose | custom
	ThemeColor string `json:"themeColor"` // 自选主题色 #rrggbb
}

func defaultBG() bgSettings {
	return bgSettings{Type: "preset", Value: "warm", Kind: "image", Fit: "auto", Scrim: 40,
		BubbleA: 62, HeaderA: 74, ComposerA: 78, EdgeBlur: 18, Snow: 50, Theme: "auto", ThemeColor: "#d8a24a"}
}

var (
	bgMu  sync.Mutex
	bgCur = defaultBG()
)

func bgFile(dir string) string { return filepath.Join(dir, "bg.json") }

func loadBG(dir string) {
	b, err := os.ReadFile(bgFile(dir))
	if err != nil {
		return
	}
	// 先铺默认值再反序列化：老版本写的 bg.json 没有新字段，缺的按默认算
	s := defaultBG()
	if json.Unmarshal(b, &s) != nil {
		return
	}
	bgMu.Lock()
	bgCur = sanitizeBG(s)
	bgMu.Unlock()
}

func getBG() bgSettings {
	bgMu.Lock()
	defer bgMu.Unlock()
	return bgCur
}

func setBG(dir string, s bgSettings) {
	bgMu.Lock()
	defer bgMu.Unlock()
	bgCur = s
	b, _ := json.Marshal(s)
	tmp := bgFile(dir) + ".tmp"
	if os.WriteFile(tmp, b, 0644) == nil {
		os.Rename(tmp, bgFile(dir))
	}
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func sanitizeBG(s bgSettings) bgSettings {
	switch s.Type {
	case "preset", "item", "url":
	default:
		s = defaultBG()
		return s
	}
	if s.Type == "preset" {
		known := map[string]bool{"warm": true, "graphite": true, "indigo": true, "moss": true, "clay": true, "black": true}
		if !known[s.Value] {
			s.Value = "warm"
		}
	}
	if len(s.Value) > 2048 {
		s.Value = ""
	}
	if s.Kind != "video" {
		s.Kind = "image"
	}
	switch s.Fit {
	case "cover", "contain", "auto":
	default:
		s.Fit = "auto"
	}
	s.Blur = clampInt(s.Blur, 0, 24)
	s.Scrim = clampInt(s.Scrim, 0, 85)
	s.BubbleA = clampInt(s.BubbleA, 0, 100)
	s.BubbleB = clampInt(s.BubbleB, 0, 20)
	if s.HeaderA == 0 {
		s.HeaderA = 74
	} else {
		s.HeaderA = clampInt(s.HeaderA, 10, 100)
	}
	if s.ComposerA == 0 {
		s.ComposerA = 78
	} else {
		s.ComposerA = clampInt(s.ComposerA, 10, 100)
	}
	s.EdgeBlur = clampInt(s.EdgeBlur, 0, 40)
	s.Snow = clampInt(s.Snow, 0, 100)
	switch s.Theme {
	case "auto", "amber", "sky", "moss", "violet", "rose", "custom":
	default:
		s.Theme = "auto"
	}
	if !isHexColor(s.ThemeColor) {
		s.ThemeColor = "#d8a24a"
	}
	return s
}

func isHexColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for i := 1; i < 7; i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// 不依赖系统 MIME 表（各台机器不一定全），内联显示还是下载由这里决定。
var mimeByExt = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
	".gif": "image/gif", ".webp": "image/webp", ".avif": "image/avif",
	".bmp": "image/bmp", ".svg": "image/svg+xml",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".webm": "video/webm",
	".ogv": "video/ogg", ".mov": "video/quicktime",
}

func inlineMime(name string) string {
	if ct, ok := mimeByExt[strings.ToLower(filepath.Ext(name))]; ok {
		return ct
	}
	return "application/octet-stream"
}

func diskFree(path string) uint64 { _, f := diskStat(path); return f }

const pageHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,maximum-scale=1,interactive-widget=resizes-content">
<meta name="theme-color" content="#15140f">
<link rel="icon" type="image/png" href="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAYAAACqaXHeAAAAAXNSR0IArs4c6QAAAARnQU1BAACxjwv8YQUAAAAJcEhZcwAADsMAAA7DAcdvqGQAAAqJSURBVHhe3dtpcBPnGQdwf+y0KNZpaXclrWRL8gU+MLbxhYGCTaEhXCmBTEFQQsxlDDRQSAuElhAgjUPSQJwAJpnpQDs0bgMUjB1sjgSKIQSacKQw9CCYy5a57Jl+6NN53vXK0rva1UpmBss7858BBrB///fYXWs3Lk7lwfMmi5s3eZMcxm0uh6mpOyAmSQxvJEmUidOuHIfNoBjeqpfEbtU3CdHV2lhdBW+Od9Dff9RHEm8a43aamtzOHqyYdA8DGSksDBKTzJAMlItHOekei2LS3GZJkpPMWIAQToiN04OV012ysXov7VF9uHlTlgjHIHZoNg+jitwwdngKyQ8L3TBiaJKqDA+X/OgyssAV9P3kZ/GkFCyhO+c4zjCc9ikeHj5hgttp7BLgFijNTyL/eV6mHdLclj4x7bunftDIu5wmyEq3kkLxe/YkCkVYWR2wrK6CdoY8cJ2Loz4kw0pGPDOVlUz/voYPGHGSVJcZRhS4IGeQlRRAwmi30d6gQxh5E3gSTVCU4ySh4bGAF4NoLKB4iBNsnFACx+h+QbvJIax5YdrjPxiSYZfAYw0vJs3D9JTAYOIn0P44l9N4DvG5mXYoHOyQwGMVLwaXMW6QWADLaFt5nv+eHy9OfTxV4WZHw2MdL6x/HZkFuIlzjBY4Jr7KX4DbaTyJBeDOGYsbnho8Jok3kI3RymiBtWhbCT6ZNzsQjxc0eL7ur3hh1LXkWgYv1jiLFjhz/PA4F2+sQiiue3rj6294RON1DVrx16xFWx3ncph2I7as2AMpLnO/xmNw+pcPSxaXwUksgNzU4KVkf8eLwYs7p80AbIL2epzLYbyOI48zIJbxBYMdqvCY0rxE8DgTgDVrAWcAOf3hTUWs4RN5AyycngfX6lfCgul5qvAhCxDPALGCx+v8FbML4NqBSnh04R24d2QR5GZYVeERLSkA7+VJAX0cj/D1i4bB9f1z4X7LOnh8aTvcO7oELuyZqRovKQBHPbAAGt0X8FlpLGxZPgpaD8+HtqbFZNQ7r9RC2/HlcPez+bBzzRjV+NAFJDOkABr9tPH5WXaoXTcO2poWQVvTQvB9vpKMeue3u6D981cJ/m7jPJg3NVs1PrAAhhTAGxULoLF0aCwdGq0GP7rQBXvfnARtzQgX8A/ObiRwTMfpdX78ncZ5kDuIk6Dl8CELwLNAqAJoLB0aS4dGh8NPGpUK+96ZAm3NlX58+/Gl8OjrrX78g7ObgvBf7f6pBK2ExwwTC0iIhziEhiqAxtKhsXRotBJ+xnOZ0LzjRWgn8B58x6k10Hl5px//8PyWIPydhgrYvrpcAlfC46iTAhwm+QJoLB0aS4dGy+EXTMuFL3fPgvaji4Pw7c1V8PCr30Lntx/58TgL7h5ZGIS/3VABi6fnRIQPLMASqgAaS4fG0qHRNB5Pu8tmFsDXe+cIcApPNrqLNUF4/P29pioJ/vbhl2FknnBjoxaPo44FuEMVQGPp0Fg6NDoQj3dha+eVwtV9FdB+tCok/sGZ16HrSm0w/vIOaDu2LCT+6p9nR4yXLQB/lEyDnwQ+O52DDVUj4d+HFoDvGMKl+PZjS+HRhXehi8B78Lj+20+sCInH7NkwLmI8oqUFeJQLoLF0aDSmIMsO764aA7ePVILv2BJZfMepX0Ln5R1S/JVd4Du1WhZ/u34uvDIjL2K8pAAEKhVAY+nQ8OH5Tvh4/XjwHV8KvuMIl8EfrYIHX24k8FD4jpb1ivhb9XPJ+qfR4fARFUBj6QTCy4rdUPf289BB4Mp434kV8PibrbL4B+c2h8VfrfNK0GrwgQWYTQoF0Fg6InxyWRo0fvAidJxYpgp///Rr0HllpyxeONcvUMTfqn8J9rw+VgJXgxcLwLORbAE0lg7CvROz4G+/nyXAVeB9R5fAw/NvQdc/BHgoPJ7r7322MCz+1qGX4JUZuVHhSQG5CgXQWDpkg8vmychjfj6rkOzymD9VT4GGmunQUDMNbjVW+vEdX6yCxxc/UMQ/vvQh3GuuUoW/dWgOlBcmRoVHtGwBNJYOveGJoa/w6Lu6i3+YqYjH0x2e69Xi//XpbHBY9VHh5QvIVy6ARqvF56QzUL8+F07XjIOHf98mxV/ZBe0nVqrGtx6cA/urx0eND1kAXqUpFUCj1eIx5UVOUgDm+JYR0HYGr/F78L5TayPCtx78Gbz2cmHUeEkBCFQqgEZHgsfMn5zuLwDTuLEAbhxZRfD3WzZEjMc8W+qOGh9RATQ6Ujz+AHOVNzuoADHf/HFOVPh//sVLvodo8YEFJBifkS+ARkeDx7y1ME+CP/hGCXicBnIvHwn+5l9nw77q8b3CiwXgD4JkC6DR0eIxtSsLg/ANG4sJXvwZ3vZflanGY9bMLegVPmwBNLo3eMzedcU9+E3FkJ3a/fl8wG0s3tWpwd88MAt+XJLUKzyiZQug0b3FYz5dX9K9+RVCUTYnwWOcNj3UvTk+LP67A7PA7TBK0JHgIy6gN3hM/cYSgh9dwIfEi8ELm082PauIb9o6UYKOFB+yAHziMlQBvcXjpzW45qeVuRXx4kUNlnD4dxND4r/b74XNi0sk8EjxkgIQGqqAJ4HHhBt5+obG4zRB8/uTJfgb+70wtTzFj/aOc8MX742Cyx+PhTM1ZbDamwE2RhcWr6qAJ4WP5OOqwOAjO83bJgXhb+ybCa7u9T/3uWQCp/ObOdlh8YEFmAwaaQFPGy9e4eFm1/LRT/z4I+9N8I/+2ZoyAv7PoUp4fG0vtDa96i/BZTco4v0F2EMU0Ffw4nl+cBoDLbueJwVsriwm+LyBjB/735uNAB1n4H/tp/x/Vl5gl4DplOQ6FQroI3hxtAenMtBSOwWmlieT3+M6v7BzDMHeObmBFOA7v81fQIZbuMSVC6KDCrBzulb8hHh0sbvP4cVkpzJk/Ytr++1FQyTrH7NnTbEETOMlBdisupO8TQ8/Kk3pk3gxgZsbrvPty4cG4T/5dYni6It4DD4saWd1YNRrWnEG1CEcHx1z2IwSeF/DByY3nSFrviiDkYDl8JiykmTy9Qx6zbk4G6dbiwXgU1YZqWzM4MXQWDo0Hqc+LgGjQQNGw4DaOJ7TD0XowBQWinIc/RqPyRlog/RkRihA94MXyPPCVlbXimcAXBv42kl/xePXQyN+fYNO0xUfH68lBdg4fRWisZniIYlSdD/AB42+XgMG3YBq/+Py+PIAzgIsAZcB/qX+hsebPlz7JsMzZPRNpu9b/AWQWcDqvQjF10pK8xPBk5jQb/AsIzwVwiRou0dfszYILx5WVleNYCdvJCXguzaxjseRRzxrEfB6naaOdgcdHKs9iCXwVgN5xQTfFcQLpVjD49fDt19w2osjr9drzvk3PqUD368TRz4zjYOR3S9N4m1qX8fznIE8lYK7PRaAa14ceVV48WAtugrWovXhyNtZPWSmcuSGCR+rxwcNlYJTTlVyexcc3cDg/Qx+xokPf2P53eu9S3bNhzt4Pl7LWrQbWLO2SxxxvHtMTkwgDxoqxmEiwQcRQkV8OUMu4oPbsrFLgzNPuMLTELxRN6BWsttHc+BpkjXrXuAs2lrOrL1ET/enPe3FGA0Drhv0mt0mvcarFv5/jL29A9PSJqUAAAAASUVORK5CYII=">
<title>Drop</title>
<style>
:root{--accent:#d8a24a;--accent-ink:#1a1710;--surface:#15140f;--surface-2:#191811;--panel:#1b1a14;--line:#26241c;--bubble:38,36,28;--bubble-me:49,44,28;--bubble-border:#35322a;--bubble-me-border:#514527;--side-blur:18px;--app-veil:0.48;--side-veil:0.48}
*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}
html,body{height:100%;overflow:hidden}
body{margin:0;position:fixed;inset:0;background:#0e0d0a;color:#eee7d7;font:15px/1.55 -apple-system,"PingFang SC","Microsoft YaHei",sans-serif;
  display:flex;justify-content:center;overscroll-behavior:none}
/* 电脑上是居中一列，手机上铺满；高度由脚本按可视区实时设定，键盘弹出时不会留白 */
#app{position:relative;width:100%;max-width:760px;height:100vh;height:var(--app-h,100dvh);display:flex;flex-direction:column;
  background:var(--surface);border-left:1px solid var(--line);border-right:1px solid var(--line);overflow:hidden}
@media (max-width:760px){ #app{border-left:0;border-right:0} }
/* 手机上万一还有几像素没贴合，让露出的底色和页面一致，看不出断层 */
@media (max-width:760px){ body{background:var(--surface)} }
header{position:absolute;top:10px;left:12px;right:12px;z-index:12;display:flex;align-items:center;gap:9px;margin:0;padding:7px 8px 7px 10px;border:0;border-radius:20px;
  background:color-mix(in srgb,var(--ux-surface) var(--header-a,74%),transparent);
  -webkit-backdrop-filter:blur(18px) saturate(1.15);backdrop-filter:blur(18px) saturate(1.15);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.06),0 0 0 1px rgba(238,231,215,.10),0 1px 2px rgba(0,0,0,.25),0 14px 30px -22px rgba(0,0,0,.65)}
body.has-bg header{background:color-mix(in srgb,var(--ux-surface) var(--header-bg-a,62%),transparent);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.09),0 0 0 1px rgba(238,231,215,.16),0 1px 2px rgba(0,0,0,.25),0 14px 30px -22px rgba(0,0,0,.65)}
header b{font-size:16px;font-weight:800;letter-spacing:-.03em}
.brand-mark{width:26px;height:26px;border-radius:9px;display:grid;place-items:center;flex:none;
  background:linear-gradient(140deg,var(--accent),color-mix(in srgb,var(--accent) 55%,#1a1710));
  box-shadow:inset 0 0 0 1px rgba(255,255,255,.22),0 4px 10px -4px rgba(0,0,0,.5)}
.brand-mark svg{width:16px;height:16px;fill:none;stroke:#fff;stroke-width:1.9;stroke-linecap:round;stroke-linejoin:round}
#feed{position:absolute;inset:0;z-index:1;min-height:0;overflow-y:auto;
  padding:calc(var(--header-bottom,58px) + 8px) 14px calc(var(--composer-h,136px) + 10px);
  display:flex;flex-direction:column;gap:10px;
  scrollbar-width:thin;scrollbar-color:#3a3528 transparent}
#app::before,#app::after{content:'';position:absolute;left:0;right:0;z-index:11;pointer-events:none}
#app::before{top:0;height:10px;background:linear-gradient(180deg,var(--surface),transparent)}
#app::after{bottom:0;height:46px;background:linear-gradient(180deg,transparent,var(--surface) 75%)}
body.has-bg #app::before{background:linear-gradient(180deg,rgba(14,13,10,.55),transparent)}
body.has-bg #app::after{background:linear-gradient(180deg,transparent,rgba(14,13,10,.62) 75%)}
#feed::-webkit-scrollbar{width:6px;height:6px}
#feed::-webkit-scrollbar-thumb{background:#3a3528;border-radius:3px}
#feed::-webkit-scrollbar-thumb:hover{background:#4b4433}
#feed::-webkit-scrollbar-track{background:transparent}
.msg{max-width:80%;display:flex;flex-direction:column;gap:5px;align-self:flex-start;min-width:0;position:relative}
.msg.me{align-self:flex-end;align-items:flex-end}
@media (min-width:761px){.msg{max-width:68%}}
.bub{max-width:100%;padding:10px 13px 9px;border-radius:18px 18px 18px 6px;position:relative;word-break:break-word;
  background:rgba(var(--bubble),var(--bubble-a,.62));border:1px solid var(--bubble-border);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.05),0 1px 2px rgba(0,0,0,.18),0 10px 24px -18px rgba(0,0,0,.55)}
.msg.me .bub{border-radius:18px 18px 6px 18px;background:rgba(var(--bubble-me),var(--bubble-a,.62));
  border-color:color-mix(in srgb,var(--accent) 28%,var(--bubble-me-border));
  box-shadow:inset 0 1px 0 rgba(255,255,255,.07),0 1px 2px rgba(0,0,0,.18),0 10px 24px -18px rgba(0,0,0,.55)}
body.has-blur .bub{-webkit-backdrop-filter:blur(var(--bubble-b,0px));backdrop-filter:blur(var(--bubble-b,0px))}
.msg .txt{white-space:pre-wrap;word-break:break-word;overflow-wrap:anywhere}
.msg .file-row{display:flex;align-items:center;gap:10px;min-width:0}
.msg .fic{width:34px;height:34px;border-radius:11px;flex:none;display:grid;place-items:center;
  background:color-mix(in srgb,var(--accent) 14%,transparent);color:var(--accent)}
.msg .fic svg{width:18px;height:18px;fill:none;stroke:currentColor;stroke-width:1.8;stroke-linecap:round;stroke-linejoin:round}
.msg .fmeta{min-width:0}
.msg .fname{font-weight:650;display:block;margin-bottom:1px;overflow-wrap:anywhere}
.msg .fsub{color:#938b78;font-size:12px;display:block}
.msg .meta{display:flex;gap:8px;align-items:center;margin-top:6px;font-size:11px;color:#938b78}
.msg.me .meta{justify-content:flex-end}
.msg .meta .who{color:#c2b89f;font-weight:600}
.msg .meta .t{font-variant-numeric:tabular-nums;opacity:.85}
.msg .acts{display:flex;gap:6px;align-items:center}
.msg.me .acts{justify-content:flex-end}
.msg .acts button,.msg .acts a{height:28px;padding:0 10px;border-radius:999px;display:inline-flex;align-items:center;gap:4px;
  font-size:11.5px;font-weight:600;font-family:inherit;cursor:pointer;text-decoration:none;
  background:color-mix(in srgb,var(--ux-surface-2) 72%,transparent);border:0;color:#b3a98f;
  box-shadow:inset 0 0 0 1px rgba(238,231,215,.10),0 4px 10px -8px rgba(0,0,0,.6);
  -webkit-backdrop-filter:blur(10px);backdrop-filter:blur(10px);
  transition:background .2s,color .2s,transform .3s var(--ux-spring)}
.msg .acts button:hover,.msg .acts a:hover{color:var(--ux-ink);background:color-mix(in srgb,var(--ux-surface-2) 90%,transparent)}
.msg .acts button:active,.msg .acts a:active{transform:scale(.94)}
.msg .acts button:focus-visible,.msg .acts a:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
.msg .acts a{color:var(--accent)}
.msg.pending .bub{opacity:.78;border-style:dashed;border-color:color-mix(in srgb,var(--accent) 42%,var(--bubble-me-border))}
.msg.pending .meta .pend{color:var(--accent);font-weight:650}
.msg.in{animation:msg-in .45s var(--ux-spring)}
.msg.me.in{transform-origin:100% 100%;animation:msg-up .55s var(--ux-spring)}
@keyframes msg-in{from{opacity:0;transform:translateY(14px) scale(.94)}}
@keyframes msg-up{from{opacity:0;transform:translateY(40px) scale(.6)}}
@media (prefers-reduced-motion:reduce){.msg.in,.msg.me.in{animation:none}}
.empty{color:#6f6a5c;text-align:center;margin:auto;font-size:14px;line-height:2}
#composer{position:absolute;left:0;right:0;bottom:0;z-index:14;border-top:0;padding:8px 12px 10px;background:transparent;pointer-events:none}
#composer .u452.lx-composer{pointer-events:auto}
#foot{font-size:11px;color:#6f6a5c;text-align:center;padding:4px 0 2px}
.ph{display:flex;align-items:center;justify-content:space-between}
.ph b{font-size:15px;font-weight:600}
.sect{color:#8d8674;font-size:11px;margin:15px 0 2px}
/* ---------- 背景 ---------- */
/* 背景只铺中间那一列，和 #app 同宽；手机上是满宽，电脑上两侧留底色 */
/* 两侧：同一张图的模糊铺底，让电脑上的留白不显得死黑 */
#bgside{position:fixed;inset:0;z-index:-2;overflow:hidden;pointer-events:none;background:#0b0a08}
#bgside .bgimg{position:absolute;inset:-8%;background-size:cover;background-position:center;filter:blur(var(--side-blur,18px)) saturate(1.08)}
#bgside::after{content:'';position:absolute;inset:0;background:rgba(12,11,8,var(--side-veil,.48))}
#bg{position:fixed;top:0;bottom:0;left:0;right:0;margin:0 auto;max-width:760px;z-index:-1;
  overflow:hidden;pointer-events:none;background:#0e0d0a}
#bg .bgimg{position:absolute;inset:-3%;background-repeat:no-repeat;background-position:center;background-size:cover}
#bg .bgvid{position:absolute;left:-3%;top:-3%;width:106%;height:106%;object-fit:cover}
#bg .bgveil{position:absolute;inset:0}
/* 下雪：后层在内容后面、透过玻璃顶栏/输入框能看到；前层是少量虚化光斑 */
#snowBack{position:absolute;inset:0;width:100%;height:100%;display:block;z-index:0;pointer-events:none}
#snowFront{position:fixed;inset:0;width:100%;height:100%;display:block;z-index:15;pointer-events:none}
body.has-bg #app{background:rgba(21,20,15,var(--app-veil,.48))}
body.has-bg #foot{color:#cfc7b4;text-shadow:0 1px 2px rgba(0,0,0,.75)}
#stat{font-size:11px;font-weight:650;color:var(--accent);background:color-mix(in srgb,var(--accent) 14%,transparent);
  border-radius:999px;padding:3px 9px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;min-width:0}
#stat:empty{display:none}
#ledBtn,#bgBtn{position:relative;overflow:hidden;align-self:center;height:34px;padding:0 12px;border-radius:999px;
  display:inline-flex;align-items:center;gap:5px;font-size:12px;font-weight:650;line-height:1;font-family:inherit;
  color:var(--ux-ink-2);text-decoration:none;cursor:pointer;border:0;
  background:linear-gradient(150deg,rgba(255,255,255,.09),rgba(255,255,255,.02) 55%,rgba(255,255,255,.05));
  box-shadow:inset 0 1px 0 rgba(255,255,255,.12),inset 0 0 0 1px rgba(238,231,215,.12),0 6px 14px -10px rgba(0,0,0,.6);
  -webkit-backdrop-filter:blur(12px) saturate(1.2);backdrop-filter:blur(12px) saturate(1.2);
  transition:background .25s,color .2s,box-shadow .25s,transform .35s var(--ux-spring)}
#ledBtn::after,#bgBtn::after{content:'';position:absolute;top:-40%;bottom:-40%;left:0;width:38%;pointer-events:none;
  background:linear-gradient(100deg,transparent,rgba(255,255,255,.22) 50%,transparent);
  transform:translateX(-150%) skewX(-12deg);transition:transform .8s var(--ux-ease)}
#ledBtn:hover,#bgBtn:hover{color:var(--ux-ink);
  box-shadow:inset 0 1px 0 rgba(255,255,255,.18),inset 0 0 0 1px rgba(238,231,215,.2),0 8px 18px -10px rgba(0,0,0,.65)}
#ledBtn:hover::after,#bgBtn:hover::after{transform:translateX(300%) skewX(-12deg)}
#ledBtn:active,#bgBtn:active{transform:scale(.95)}
#ledBtn:focus-visible,#bgBtn:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
#ledBtn{margin-left:auto}
#bgBtn svg{width:14px;height:14px;flex:none;fill:none;stroke:currentColor;stroke-width:1.8;stroke-linecap:round;stroke-linejoin:round;transition:transform .6s cubic-bezier(.3,1.4,.5,1)}
#bgBtn[aria-expanded="true"] svg{transform:rotate(90deg)}
@media (prefers-reduced-motion:reduce){#ledBtn::after,#bgBtn::after{display:none}#bgBtn svg{transition:none}}
#bgPanel{position:fixed;inset:0;background:transparent;display:none;padding:0;z-index:21}
#bgPanel.on{display:block}
#bgClose{margin-left:auto;align-self:center;background:none;border:0;color:var(--ux-ink-3);width:32px;height:32px;
  border-radius:10px;font-size:15px;cursor:pointer;display:grid;place-items:center;flex:none}
#bgClose:hover{background:var(--ux-surface-2);color:var(--ux-ink)}
#bgBody{flex:1;min-height:0;overflow-y:auto;padding:0 16px 18px;
  scrollbar-width:thin;scrollbar-color:#3a3528 transparent}
#bgBody::-webkit-scrollbar{width:6px}
#bgBody::-webkit-scrollbar-thumb{background:#3a3528;border-radius:3px}
.sw-grid{display:grid;grid-template-columns:repeat(3,1fr);gap:8px;margin-top:8px;position:relative}
.sw{height:54px;border-radius:10px;border:2px solid transparent;cursor:pointer;position:relative;padding:0;z-index:1;background-clip:padding-box}
.sw span{position:absolute;left:7px;bottom:4px;font-size:11px;color:#e6dfcd;text-shadow:0 1px 3px #000}
.pick-grid{display:grid;grid-template-columns:repeat(3,1fr);gap:8px;margin-top:8px;position:relative}
.pick{aspect-ratio:1;border-radius:10px;overflow:hidden;border:2px solid transparent;background:#232118;
  cursor:pointer;position:relative;padding:0;z-index:1}
.pick img,.pick video{width:100%;height:100%;object-fit:cover;display:block}
.pick .pick-ph{position:absolute;inset:0;display:grid;place-items:center;background:linear-gradient(135deg,#2c2a21,#17160f);color:#e6dfcd;font-size:18px;text-shadow:0 1px 3px #000}
.pick-grid.is-wait img,.pick-grid.is-wait .pick-ph,.pick-grid.is-wait .vd{visibility:hidden}
.pick .vd{position:absolute;right:5px;bottom:4px;font-size:12px;color:#fff;text-shadow:0 1px 3px #000}
.th-grid{display:grid;grid-template-columns:repeat(4,1fr);gap:6px;margin-top:8px}
.th{background:#232118;border:1px solid #3b382d;border-radius:8px;padding:7px 4px;color:#cfc7b4;font-size:11px;
  cursor:pointer;font-family:inherit;display:flex;flex-direction:column;align-items:center;gap:5px}
.th.on{border-color:var(--accent);box-shadow:0 0 0 1px var(--accent) inset}
.thdot{width:16px;height:16px;border-radius:50%;display:block}
.bgr{display:flex;align-items:center;gap:10px;margin:9px 0}
.bgr label{font-size:12px;color:#9c9584;width:46px;flex:none}
.bgr input[type=range]{flex:1;accent-color:var(--accent);height:2px}
.bgr b{font-size:12px;color:#cfc7b4;width:42px;text-align:right;font-weight:400;font-variant-numeric:tabular-nums}
.bgrow{display:flex;gap:8px;margin-top:8px}
.bgrow input[type=text]{flex:1;min-width:0;background:#232118;color:#eee7d7;border:1px solid #35322a;
  border-radius:8px;padding:8px 10px;font:13px inherit;outline:none}
.bgbtn{background:#2e2b22;border:1px solid #3b382d;color:#cfc7b4;border-radius:8px;padding:8px 12px;
  font-size:13px;cursor:pointer;font-family:inherit;flex:none}
.bgbtn:active{background:#3a362b}
.bgnote{color:#6f6a5c;font-size:11px;margin-top:6px}

/* ---------- Lucian UX/UI Prompt tokens：Drop 只有深色主题，直接映射到现有配色 ---------- */
/* Lucian UX/UI Prompt tokens · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/ */
:root{
  --ux-page:#0e0d0a;--ux-surface:var(--surface);--ux-surface-2:var(--surface-2);--ux-surface-3:#232118;
  --ux-ink:#eee7d7;--ux-ink-2:#b3a98f;--ux-ink-3:#8d8674;
  --ux-line:rgba(238,231,215,.09);--ux-line-2:#35322a;
  --ux-accent:var(--accent);--ux-accent-2:#4ea3d8;--ux-accent-soft:rgba(216,162,74,.14);--ux-accent-ink:var(--accent-ink);
  --ux-mint:#4ade80;--ux-warn:#ff9a4d;--ux-danger:#c9663f;
  --ux-glass:rgba(21,20,15,.72);--ux-glass-line:rgba(238,231,215,.12);
  --ux-shadow:rgba(0,0,0,.35);--ux-shadow-strong:rgba(0,0,0,.6);
  --ux-grad:linear-gradient(120deg,var(--accent),color-mix(in srgb,var(--accent) 65%,#fff));
  --ux-ease:cubic-bezier(.2,.8,.2,1);--ux-spring:cubic-bezier(.34,1.45,.64,1);
}
.ux,.ux *,.ux *::before,.ux *::after{box-sizing:border-box}
.ux{font-family:inherit;color:var(--ux-ink);-webkit-font-smoothing:antialiased;letter-spacing:-.01em;-webkit-tap-highlight-color:transparent;word-break:keep-all;overflow-wrap:break-word}
:where(.ux) :is(button,input,textarea,select){font:inherit;color:inherit}
:where(.ux) button{cursor:pointer}
.ux :focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.ux [hidden]{display:none!important}
@media (prefers-reduced-motion:reduce){.ux,.ux *,.ux *::before,.ux *::after{animation-duration:.001ms!important;animation-iteration-count:1!important;transition-duration:.001ms!important;scroll-behavior:auto!important}}

/* Lucian #005 Paper plane send button · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#005 */
.u005-btn{position:relative;flex:none;width:42px;height:42px;border:0;padding:0;border-radius:50%;cursor:pointer;background:var(--ux-grad);box-shadow:0 8px 16px -8px color-mix(in srgb,var(--accent) 55%,transparent);display:grid;place-items:center;transition:transform .35s var(--ux-spring),background .35s}
.u005-btn:active{transform:scale(.9)}
.u005-btn:disabled{opacity:.45;cursor:default}
.u005-btn:disabled:active{transform:none}
.u005-btn.fly:disabled,.u005-btn.done:disabled{opacity:1}
.u005-btn:focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.u005-pl{width:24px;height:22px;transform:rotate(-18deg);transition:transform .45s var(--ux-spring),opacity .2s}
.u005-btn.fly .u005-pl{opacity:0;transform:translate(10px,-10px) rotate(-30deg) scale(.6);transition:none}
.u005-btn.back .u005-pl{animation:u005-back .6s cubic-bezier(.2,1.2,.4,1) both}
@keyframes u005-back{from{opacity:0;transform:translate(-26px,14px) rotate(10deg) scale(.7)}}
.u005-rg{position:absolute;inset:-4px;width:50px;height:50px;transform:rotate(-90deg);opacity:0;transition:opacity .2s}
.u005-rg circle{fill:none;stroke:var(--ux-accent);stroke-width:2.5;stroke-linecap:round;stroke-dasharray:145;stroke-dashoffset:145}
.u005-btn.fly .u005-rg{opacity:1}
.u005-btn.fly .u005-rg circle{transition:stroke-dashoffset 1.4s cubic-bezier(.4,0,.3,1);stroke-dashoffset:0}
.u005-ck{position:absolute;width:20px;height:20px;fill:none;stroke:#fff;stroke-width:2.6;stroke-linecap:round;stroke-linejoin:round;stroke-dasharray:24;stroke-dashoffset:24;opacity:0}
.u005-btn.done{background:linear-gradient(140deg,#4ade80,#22c58b);box-shadow:0 8px 16px -8px rgba(74,222,128,.5)}
.u005-btn.done .u005-ck{opacity:1;stroke-dashoffset:0;transition:stroke-dashoffset .35s .05s}
.u005-btn.done .u005-pl{opacity:0}
.u005{position:fixed;inset:0;pointer-events:none;z-index:30;overflow:visible;color:var(--ux-ink)}
.u005-sky{position:absolute;inset:0;width:100%;height:100%;pointer-events:none;overflow:visible}
.u005-tr{fill:none;stroke:var(--ux-accent);stroke-width:1.6;stroke-linecap:round;stroke-dasharray:1.5 6;opacity:.7;transition:opacity .6s}
.u005-fp{position:absolute;left:0;top:0;width:34px;height:30px;margin:0;pointer-events:none;filter:drop-shadow(0 6px 6px rgba(0,0,0,.3))}
.u005-fp svg{width:100%;height:100%}

/* Lucian #075 Upload progress panel · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#075 */
.u075.u075-float{position:fixed;left:50%;bottom:calc(var(--composer-h,136px) + 8px);transform:translateX(-50%);width:min(350px,calc(100vw - 24px));height:auto;display:block;z-index:20;pointer-events:none}
.u075.u075-float .u075-pan{pointer-events:auto}
.u075.u075-float:not(.is-on) .u075-pan{pointer-events:none}
.u075.u075-float .u075-body>ul{max-height:min(264px,42vh);overflow-y:auto;overflow-x:hidden;scrollbar-width:thin;scrollbar-color:#3a3528 transparent}
.u075.u075-float.is-fold .u075-body>ul{overflow:hidden}
.u075-pan{border-radius:22px;background:var(--ux-surface);box-shadow:0 0 0 1px var(--ux-line),0 24px 44px -24px var(--ux-shadow-strong);overflow:hidden;transform:translateY(30px);opacity:0;transition:transform .5s var(--ux-spring),opacity .3s}
.u075.is-on .u075-pan{transform:none;opacity:1}
.u075-hd{display:flex;align-items:center;gap:12px;width:100%;height:66px;padding:0 14px;border:0;background:none;text-align:left}
.u075-hd:focus-visible{outline:2px solid var(--ux-accent);outline-offset:-3px;border-radius:22px}
.u075-ring{position:relative;width:38px;height:38px;flex:none}
.u075-ring svg{width:100%;height:100%;transform:rotate(-90deg)}
.u075-ring circle{fill:none;stroke-width:3.5}
.u075-ring .t{stroke:var(--ux-surface-3)}
.u075-ring .p{stroke:var(--ux-accent);stroke-linecap:round;stroke-dasharray:100;stroke-dashoffset:calc(100 - var(--p,0) * 100);transition:stroke .3s}
.u075-ring i{position:absolute;inset:0;display:grid;place-items:center;color:var(--ux-mint);opacity:0;transform:scale(.5);transition:opacity .3s,transform .45s var(--ux-spring)}
.u075-ring i svg{width:18px;height:18px;transform:none;fill:none;stroke:currentColor;stroke-width:3;stroke-linecap:round;stroke-linejoin:round}
.u075.is-done .u075-ring .p{stroke:var(--ux-mint)}
.u075.is-done .u075-ring i{opacity:1;transform:none}
.u075-ht{flex:1;min-width:0}
.u075-ht b{display:block;font-size:14.5px;font-weight:800;letter-spacing:-.02em}
.u075-ht small{display:block;margin-top:2px;font-size:12px;font-weight:650;color:var(--ux-ink-3);font-variant-numeric:tabular-nums}
.u075-chev{width:18px;height:18px;fill:none;stroke:var(--ux-ink-3);stroke-width:2.2;stroke-linecap:round;stroke-linejoin:round;transition:transform .4s var(--ux-spring)}
.u075.is-fold .u075-chev{transform:rotate(180deg)}
.u075-body{display:grid;grid-template-rows:1fr;transition:grid-template-rows .45s var(--ux-ease)}
.u075.is-fold .u075-body{grid-template-rows:0fr}
.u075-body>ul{min-height:0;overflow:hidden;margin:0;padding:0 8px;list-style:none}
.u075-f{display:flex;align-items:center;gap:12px;padding:10px 6px;border-top:1px solid var(--ux-line)}
.u075-f:last-child{padding-bottom:14px}
.u075-ic{width:36px;height:36px;flex:none;border-radius:10px;display:grid;place-items:center;background:var(--c);color:#fff;font-size:10px;font-weight:850;letter-spacing:.02em}
.u075-fx{flex:1;min-width:0}
.u075-fx>b{display:flex;justify-content:space-between;gap:8px;font-size:13px;font-weight:720}
.u075-fx b span{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.u075-fx b small{flex:none;font-size:11.5px;font-weight:700;color:var(--ux-ink-3);font-variant-numeric:tabular-nums}
.u075-bar{display:block;height:5px;margin-top:7px;border-radius:3px;background:var(--ux-surface-3);overflow:hidden}
.u075-bar i{display:block;height:100%;width:100%;border-radius:inherit;background:var(--ux-accent);transform-origin:0 50%;transform:scaleX(var(--p,0));transition:background-color .3s}
.u075-f.ok .u075-bar i{background:var(--ux-mint)}
.u075-f.bad .u075-bar i{background:var(--ux-danger)}
.u075-f.bad .u075-fx b small{color:var(--ux-danger)}
.u075-st{width:30px;height:30px;flex:none;display:grid;place-items:center}
.u075-st svg{width:18px;height:18px;fill:none;stroke:var(--ux-mint);stroke-width:2.8;stroke-linecap:round;stroke-linejoin:round}
.u075-st path{stroke-dasharray:18;stroke-dashoffset:18;transition:stroke-dashoffset .35s var(--ux-ease)}
.u075-f.ok .u075-st path{stroke-dashoffset:0}
.u075-retry{width:30px;height:30px;border:0;padding:0;border-radius:9px;display:grid;place-items:center;background:color-mix(in srgb,var(--ux-danger) 12%,transparent);color:var(--ux-danger);animation:u075-in .4s var(--ux-spring)}
.u075-retry svg{stroke:currentColor;width:16px;height:16px}
.u075-retry path{stroke-dasharray:none;stroke-dashoffset:0}
.u075-retry:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
@keyframes u075-in{from{transform:scale(0)}}

/* Lucian #440 First-run empty state · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#440 */
.u440{position:relative;width:340px;height:300px;max-width:100%;display:flex;flex-direction:column;align-items:center;justify-content:center;text-align:center}
.u440.lx-empty{margin:auto}
.u440-il{width:176px;height:132px;overflow:visible;animation:u440-float 3.2s ease-in-out infinite}
@keyframes u440-float{50%{transform:translateY(-6px)}}
.u440-il .sh{fill:var(--ux-ink);opacity:.08;transform-box:fill-box;transform-origin:center;animation:u440-sh 3.2s ease-in-out infinite}
@keyframes u440-sh{50%{transform:scaleX(.86);opacity:.05}}
.u440-il .bk{fill:color-mix(in srgb,var(--ux-accent) 38%,var(--ux-surface))}
.u440-il .fr{fill:var(--ux-accent)}
.u440-il .fh{fill:#fff;opacity:.16}
.u440-il .doc rect.p{fill:var(--ux-surface);stroke:var(--ux-line-2);stroke-width:1.2}
.u440-il .doc .ln{fill:var(--ux-line-2)}
.u440-il .doc .hd{fill:var(--ux-mint)}
.u440-il .doc{opacity:0;transform:translateY(-110px) rotate(-10deg);transform-box:view-box;transform-origin:80px 50px}
.u440-il .fol{transform-box:view-box;transform-origin:80px 112px}
.u440-il .sp{fill:var(--ux-warn);transform-box:fill-box;transform-origin:center;animation:u440-tw 2.4s ease-in-out infinite}
.u440-il .sp:nth-of-type(2){animation-delay:-.8s;fill:var(--ux-mint)}
.u440-il .sp:nth-of-type(3){animation-delay:-1.6s;fill:var(--ux-accent-2)}
@keyframes u440-tw{0%,100%{transform:scale(.6);opacity:.35}50%{transform:scale(1);opacity:1}}
.u440.is-done .u440-il .doc{animation:u440-drop .8s cubic-bezier(.4,0,.6,1) forwards}
@keyframes u440-drop{0%{opacity:0;transform:translateY(-110px) rotate(-10deg)}20%{opacity:1}62%{transform:translateY(6px) rotate(2deg)}80%{transform:translateY(-3px) rotate(-1deg)}100%{opacity:1;transform:none}}
.u440.is-done .u440-il .fol{animation:u440-bump .9s cubic-bezier(.3,1.4,.5,1) .38s}
@keyframes u440-bump{0%{transform:none}25%{transform:scale(1.06,.9)}55%{transform:scale(.97,1.04)}100%{transform:none}}
.u440-burst{position:absolute;left:50%;top:50%;width:0;height:0}
.u440-burst i{position:absolute;left:-3px;top:-3px;width:6px;height:6px;border-radius:50%;background:var(--c);opacity:0}
.u440.is-done .u440-burst i{animation:u440-pop .7s cubic-bezier(.2,.8,.3,1) .42s forwards}
@keyframes u440-pop{0%{opacity:1;transform:rotate(var(--a)) translateY(0) scale(1)}100%{opacity:0;transform:rotate(var(--a)) translateY(-58px) scale(.4)}}
.u440-ill{position:relative}
.u440-h{display:grid;margin:14px 0 16px}
.u440-h b{grid-area:1/1;font-size:18px;font-weight:700;letter-spacing:-.025em;transition:opacity .25s var(--ux-ease),transform .45s cubic-bezier(.3,1.4,.5,1),filter .25s}
.u440-h b+b{opacity:0;transform:translateY(8px);filter:blur(3px)}
.u440.is-done .u440-h b:first-child{opacity:0;transform:translateY(-8px);filter:blur(3px)}
.u440.is-done .u440-h b+b{opacity:1;transform:none;filter:none;transition-delay:.45s}
.u440-desc{color:var(--ux-ink-3);font-size:13px;line-height:1.6;margin:-6px 0 16px;max-width:260px}
.u440-go{position:relative;display:inline-flex;align-items:center;gap:7px;height:44px;padding:0 20px;border:0;border-radius:999px;background:var(--ux-accent);color:var(--ux-accent-ink);font-size:14px;font-weight:650;box-shadow:inset 0 1px 0 rgba(255,255,255,.2),0 10px 22px -12px var(--ux-accent);transform:scale(var(--k,1));transition:transform .45s cubic-bezier(.34,1.7,.5,1),box-shadow .2s}
.u440-go:hover{--k:1.03}
.u440-go:active{--k:.94;transition:transform .1s var(--ux-ease)}
.u440-go svg{width:15px;height:15px;fill:none;stroke:currentColor;stroke-width:2.4;stroke-linecap:round;stroke-linejoin:round}
.u440 .u440-go:focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.u440-live{position:absolute;width:1px;height:1px;overflow:hidden;clip-path:inset(50%);white-space:nowrap}

/* Lucian #435 Toast notifications · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#435 */
.u435.lx-toast{position:fixed;left:50%;bottom:var(--toast-bottom,calc(var(--composer-h,136px) + 12px));transform:translateX(-50%);width:min(360px,calc(100vw - 12px));height:0;z-index:40;pointer-events:none}
.u435.lx-toast .u435-rg{pointer-events:none}
.u435.lx-toast.is-live .u435-rg{pointer-events:auto}
.u435-rg{position:absolute;left:22px;right:22px;bottom:20px;height:76px}
.u435-t{position:absolute;left:0;right:0;bottom:0;height:56px;display:flex;align-items:center;gap:11px;padding:0 8px 0 14px;border-radius:16px;background:var(--ux-surface);background:light-dark(var(--ux-surface),var(--ux-surface-2));box-shadow:0 0 0 1px var(--ux-line-2),0 14px 30px -14px var(--ux-shadow-strong),0 2px 6px -2px var(--ux-shadow);transform-origin:50% 100%;transform:translate3d(var(--x,0px),var(--y,0px),0) scale(var(--s,1));opacity:var(--o,1);transition:transform .62s cubic-bezier(.3,1.42,.52,1),opacity .3s var(--ux-ease);touch-action:pan-y;user-select:none;-webkit-user-select:none;cursor:grab}
.u435-t.is-drag{transition:opacity .3s var(--ux-ease);cursor:grabbing}
.u435-t>*{transition:opacity .25s var(--ux-ease)}
.u435-t.is-back>*{opacity:0}
.u435-ic{position:relative;flex:none;width:22px;height:22px}
.u435-ic>span{position:absolute;inset:0;border-radius:50%;display:grid;place-items:center;transition:opacity .25s var(--ux-ease),transform .45s cubic-bezier(.34,1.6,.5,1)}
.u435-ic .ok{background:var(--ux-mint);color:var(--ux-surface)}
.u435-ic .bk{background:var(--ux-surface-3);color:var(--ux-ink-2);opacity:0;transform:scale(.4) rotate(-90deg)}
.u435-ic svg{width:13px;height:13px;fill:none;stroke:currentColor;stroke-width:2.8;stroke-linecap:round;stroke-linejoin:round}
.u435-ic .ok path{stroke-dasharray:18;stroke-dashoffset:18;animation:u435-draw .4s var(--ux-ease) .22s forwards}
.u435-t.is-in .u435-ic .ok{animation:u435-pop .5s cubic-bezier(.34,1.7,.5,1) .08s both}
@keyframes u435-draw{to{stroke-dashoffset:0}}
@keyframes u435-pop{from{transform:scale(.3)}}
.u435-tx{flex:1;min-width:0;display:grid}
.u435-tx b{grid-area:1/1;font-size:13.5px;font-weight:600;letter-spacing:-.01em;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;transition:opacity .25s var(--ux-ease),transform .35s var(--ux-ease),filter .25s var(--ux-ease)}
.u435-tx b+b{opacity:0;transform:translateY(7px);filter:blur(3px)}
.u435-x{flex:none;width:26px;height:26px;padding:0;border:0;border-radius:8px;display:grid;place-items:center;background:none;color:var(--ux-ink-3);transition:background-color .15s,color .15s}
.u435-x:hover{background:var(--ux-surface-2);color:var(--ux-ink)}
.u435-x svg{width:12px;height:12px;fill:none;stroke:currentColor;stroke-width:2.4;stroke-linecap:round}
.u435 .u435-x:focus-visible{outline:2px solid var(--ux-accent);outline-offset:1px}
.u435-pb{position:absolute;left:16px;right:16px;bottom:0;height:2px;border-radius:2px;overflow:hidden}
.u435-pb i{display:block;height:100%;border-radius:inherit;background:var(--ux-mint);opacity:.75;transform-origin:0 50%;animation:u435-pb linear forwards}
@keyframes u435-pb{from{transform:scaleX(1)}to{transform:scaleX(0)}}
.u435-rg.is-paused .u435-pb i{animation-play-state:paused}
.u435-t.is-err .u435-ic .ok{background:var(--ux-danger);color:var(--ux-surface)}
.u435-t.is-err .u435-ic .ok path{stroke-dasharray:30;stroke-dashoffset:30}
.u435-t.is-err .u435-pb i{background:var(--ux-danger)}
@media (prefers-reduced-motion:reduce){.u435-pb{display:none}}

/* Lucian #336 Bottom sheet with three detents · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#336 */
.u336.lx-sheet{position:fixed;inset:0;width:auto;height:auto;max-width:none;border-radius:0;background:transparent;box-shadow:none;overflow:hidden;--p:1}
.u336.lx-sheet .u336-dim{position:absolute;inset:0;background:#000;opacity:calc(.35 + .35 * var(--p));pointer-events:none;transition:opacity .2s}
.u336.lx-sheet .u336-sh{position:absolute;left:0;right:0;bottom:0;margin:0 auto;width:100%;max-width:420px;height:92vh;border-radius:26px 26px 0 0;background:var(--ux-surface);box-shadow:0 -8px 30px -10px rgba(0,0,0,.35),0 0 0 1px var(--ux-line);will-change:transform;display:flex;flex-direction:column;overflow:hidden}
.u336.lx-sheet.is-anim .u336-sh{transition:transform .45s cubic-bezier(.3,1.1,.4,1);pointer-events:none}
.u336.lx-sheet.is-anim .u336-dim{opacity:var(--dim-o,.35);transition:opacity .3s var(--ux-ease)}
.u336.lx-sheet .u336-hd{position:relative;flex:none;padding:22px 16px 10px 20px;display:flex;align-items:baseline;gap:8px;touch-action:none;cursor:grab;user-select:none}
.u336.lx-sheet .u336-hd:active{cursor:grabbing}
.u336.lx-sheet .u336-hd b{font-size:19px;font-weight:880;letter-spacing:-.03em;color:var(--ux-ink)}
.u336.lx-sheet .u336-hd span{font-size:12.5px;font-weight:700;color:var(--ux-ink-3)}
.u336.lx-sheet .u336-gr{position:absolute;left:50%;top:4px;width:60px;height:18px;margin-left:-30px;border:0;padding:0;background:none;border-radius:9px}
.u336.lx-sheet .u336-gr::before{content:"";position:absolute;left:12px;right:12px;top:7px;height:5px;border-radius:3px;background:var(--ux-line-2)}
.u336.lx-sheet .u336-gr:focus-visible{outline:2px solid var(--ux-accent)}

/* Lucian #416 Tabs · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#416 */
.u416.lx-tabs{position:relative;width:100%;height:auto;display:block;margin-top:8px;color:var(--ux-ink)}
.u416.lx-tabs .u416-tl{position:relative;display:flex;width:100%;padding:4px;border-radius:14px;background:var(--ux-surface-2);box-shadow:inset 0 0 0 1px var(--ux-line)}
.u416.lx-tabs .u416-th{position:absolute;top:4px;bottom:4px;left:var(--l,4px);right:var(--r,4px);border-radius:10px;background:var(--ux-surface);box-shadow:0 0 0 1px var(--ux-line),0 1px 2px var(--ux-shadow),0 6px 14px -8px var(--ux-shadow-strong);transition:left var(--tl,.5s) cubic-bezier(.3,1.25,.45,1),right var(--tr,.5s) cubic-bezier(.3,1.25,.45,1)}
.u416.lx-tabs .u416-tab{position:relative;z-index:1;flex:1;width:auto;height:34px;border:0;border-radius:10px;background:none;font-size:13px;font-weight:650;color:var(--ux-ink-3);transition:color .25s}
.u416.lx-tabs .u416-tab:hover{color:var(--ux-ink-2)}
.u416.lx-tabs .u416-tab[aria-selected="true"]{color:var(--ux-ink)}
.u416.lx-tabs .u416-tab:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
@media (prefers-reduced-motion:reduce){.u416.lx-tabs .u416-th{transition:none!important}}

/* Lucian #017 Tilting value bubble slider · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#017 */
.u017{position:relative;width:100%;max-width:330px;height:auto;margin:0 auto;display:flex;flex-direction:column;justify-content:center;padding:6px 22px 8px}
.u017.lx-slider{max-width:none;padding:2px 4px 0;margin:0}
.u017-head{display:flex;align-items:baseline;justify-content:space-between;margin-bottom:58px}
.u017-head b{font-size:16px;font-weight:720;letter-spacing:-.02em}
.u017-head span{font-size:13px;color:var(--ux-ink-3)}
.u017-track{position:relative;height:12px;border-radius:999px;background:var(--ux-surface-3);box-shadow:inset 0 1px 2px rgba(0,0,0,.08);cursor:pointer;touch-action:none}
.u017-fill{position:absolute;left:0;top:0;bottom:0;width:calc(var(--v) * 100%);border-radius:inherit;background:linear-gradient(90deg,#b98a3e,#ffcf7a)}
.u017-fill::after{content:"";position:absolute;inset:0;border-radius:inherit;background:linear-gradient(180deg,rgba(255,255,255,.35),transparent 60%)}
.u017-thumb{position:absolute;left:calc(var(--v) * 100%);top:50%;width:32px;height:32px;margin:-16px 0 0 -16px;border-radius:50%;background:#fff;cursor:grab;box-shadow:0 0 0 3px var(--ux-accent),0 8px 18px -6px rgba(0,0,0,.5);transition:transform .35s var(--ux-spring),box-shadow .3s var(--ux-ease)}
.u017-thumb:hover{transform:scale(1.08)}
.u017.is-drag .u017-thumb{cursor:grabbing;transform:scale(1.15);box-shadow:0 0 0 3px var(--ux-accent),0 0 0 10px color-mix(in srgb,var(--ux-accent) 18%,transparent),0 8px 18px -6px rgba(0,0,0,.5)}
.u017-thumb:focus-visible{outline:none;box-shadow:0 0 0 3px var(--ux-accent),0 0 0 8px color-mix(in srgb,var(--ux-accent) 35%,transparent)}
.u017-bub{position:absolute;left:calc(var(--v) * 100%);bottom:28px;transform-origin:50% 100%;transform:translateX(-50%) rotate(var(--tilt,0deg)) scale(var(--bs,1));transition:transform .55s var(--ux-spring);pointer-events:none}
.u017.is-drag .u017-bub{--bs:1.1;transition:transform .12s linear}
.u017-bub span{display:block;padding:9px 14px;border-radius:14px;background:var(--ux-ink);color:var(--ux-page);font-size:16px;font-weight:760;letter-spacing:-.02em;white-space:nowrap;font-variant-numeric:tabular-nums;box-shadow:0 12px 24px -12px var(--ux-shadow-strong)}
.u017-bub::after{content:"";position:absolute;left:50%;bottom:-5px;width:12px;height:12px;margin-left:-6px;border-radius:2px;background:var(--ux-ink);transform:rotate(45deg)}
.u017-ticks{display:flex;justify-content:space-between;margin-top:18px;font-size:12px;font-weight:600;color:var(--ux-ink-3);font-variant-numeric:tabular-nums}
.u017-ticks span{position:relative;transition:color .3s var(--ux-ease)}
.u017-ticks span.on{color:var(--ux-ink)}
.u017-ticks span::before{content:"";position:absolute;left:50%;top:-10px;width:2px;height:5px;margin-left:-1px;border-radius:1px;background:currentColor;opacity:.6}

/* Lucian #479 Color picker · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#479 */
.u479.lx-picker{position:relative;width:100%;max-width:none;height:auto;margin:8px 0 0;padding:0;display:grid;place-items:center}
.u479.lx-picker .u479-c{position:relative;width:100%;max-width:100%;padding:12px;border-radius:16px;background:var(--ux-surface-2);box-shadow:0 0 0 1px var(--ux-line),0 1px 2px var(--ux-shadow),0 18px 36px -26px var(--ux-shadow-strong)}
.u479.lx-picker .u479-sv{position:relative;height:110px;border-radius:12px;background:linear-gradient(0deg,#000000,rgba(0,0,0,0)),linear-gradient(90deg,#FFFFFF,var(--u479-hc,#4D2EFF));box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);cursor:crosshair;touch-action:none}
.u479.lx-picker .u479-hue{position:relative;height:14px;margin-top:14px;border-radius:7px;background:linear-gradient(90deg,#FF0000,#FFFF00 16.67%,#00FF00 33.33%,#00FFFF 50%,#0000FF 66.67%,#FF00FF 83.33%,#FF0000);box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);cursor:pointer;touch-action:none}
.u479 .u479-h{position:absolute;left:calc(var(--u479-x) * 100%);top:calc(var(--u479-y) * 100%);width:22px;height:22px;margin:-11px 0 0 -11px;border-radius:50%;background:var(--u479-c);box-shadow:0 0 0 3px #FFFFFF,0 0 0 4px rgba(0,0,0,.18),0 4px 10px rgba(0,0,0,.35);outline:none;transform:scale(var(--u479-k,1));transition:left .55s cubic-bezier(.34,1.45,.5,1),top .55s cubic-bezier(.34,1.45,.5,1),transform .45s cubic-bezier(.34,1.9,.5,1);cursor:grab}
.u479 .u479-hue .u479-h{top:50%}
.u479 .u479-h.is-press{--u479-k:1.28}
.u479 .u479-h.is-drag{transition:transform .45s cubic-bezier(.34,1.9,.5,1);cursor:grabbing}
.u479 .u479-h:focus-visible{box-shadow:0 0 0 3px #FFFFFF,0 0 0 5px var(--ux-accent),0 4px 10px rgba(0,0,0,.35)}
.u479 .u479-row{display:flex;align-items:center;gap:8px;margin-top:14px;padding-right:2px}
.u479 .u479-pv{flex:none;display:grid;place-items:center;width:44px;height:32px;border-radius:10px;background:var(--u479-c);color:var(--u479-fg,#FFFFFF);font-size:14px;font-weight:800;letter-spacing:-.02em;box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);transition:color .25s}
.u479 .u479-hx{position:relative;flex:1;min-width:0}
.u479 .u479-hx span{position:absolute;left:9px;top:50%;margin-top:-8px;font-size:13px;line-height:16px;font-weight:600;color:var(--ux-ink-3);pointer-events:none}
.u479 .u479-hx input{width:100%;height:32px;padding:0 4px 0 21px;border:0;border-radius:10px;background:var(--ux-surface);box-shadow:inset 0 0 0 1px var(--ux-line-2);font-size:13px;font-weight:650;letter-spacing:.02em;color:var(--ux-ink);font-variant-numeric:tabular-nums;text-transform:uppercase;outline:none;transition:box-shadow .2s}
.u479 .u479-hx input:focus{box-shadow:inset 0 0 0 1px var(--ux-accent),0 0 0 3px var(--ux-accent-soft)}
.u479 .u479-hx input:focus-visible{outline:none}
.u479 .u479-hx.is-bad{animation:u479-shake .38s cubic-bezier(.36,.07,.19,.97)}
.u479 .u479-hx.is-bad input{box-shadow:inset 0 0 0 1px var(--ux-danger)}
@keyframes u479-shake{25%,75%{transform:translateX(-3px)}50%{transform:translateX(3px)}}
.u479 .u479-sws{display:flex;gap:7px;margin:0;padding:0;list-style:none}
.u479 .u479-sw{position:relative;width:21px;height:21px;padding:0;border:0;border-radius:50%;background:var(--u479-s);box-shadow:inset 0 0 0 1px rgba(0,0,0,.1);transition:transform .4s cubic-bezier(.34,1.8,.5,1)}
.u479 .u479-sw:hover{transform:scale(1.15)}
.u479 .u479-sw:active{transform:scale(.9);transition-duration:.1s}
.u479 .u479-sw::after{content:"";position:absolute;inset:-3.5px;border-radius:50%;box-shadow:0 0 0 1.5px var(--u479-s);opacity:0;transform:scale(.7);transition:opacity .2s,transform .4s cubic-bezier(.34,1.8,.5,1)}
.u479 .u479-sw[aria-pressed="true"]::after{opacity:1;transform:none}
.u479 .u479-sw:focus-visible{outline:2px solid var(--ux-accent);outline-offset:5px}

/* Lucian #015 Plan radio cards · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#015 */
.u015-frame{position:absolute;left:0;top:0;width:0;height:0;border-radius:12px;pointer-events:none;z-index:0;opacity:0;
  box-shadow:0 0 0 2px var(--ux-accent),0 18px 36px -20px color-mix(in srgb,var(--ux-accent) 70%,transparent);
  background:linear-gradient(135deg,color-mix(in srgb,var(--ux-accent) 9%,transparent),transparent 70%);
  transition:left .55s var(--ux-spring),top .55s var(--ux-spring),width .55s var(--ux-spring),height .55s var(--ux-spring),opacity .25s var(--ux-ease)}
.u015-frame.is-on{opacity:1}
.u015-dot{position:absolute;right:5px;top:5px;width:20px;height:20px;border-radius:50%;background:var(--ux-accent);color:var(--ux-accent-ink);
  display:grid;place-items:center;opacity:0;transform:scale(.4);box-shadow:0 2px 6px rgba(0,0,0,.35);
  transition:opacity .2s var(--ux-ease),transform .45s var(--ux-spring)}
.u015-dot svg{width:12px;height:12px;fill:none;stroke:currentColor;stroke-width:2.8;stroke-linecap:round;stroke-linejoin:round}
[aria-checked="true"]>.u015-dot{opacity:1;transform:none}

/* Lucian #008 Copy button that turns into a check · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#008 */
.u008-btn{position:relative;flex:none;width:46px;height:46px;border:0;padding:0;border-radius:13px;background:var(--ux-surface-2);color:var(--ux-ink-2);display:grid;place-items:center;transition:background-color .35s var(--ux-ease),color .35s var(--ux-ease),transform .45s var(--ux-spring)}
.u008-btn:hover{background:var(--ux-surface-3);color:var(--ux-ink)}
.u008-btn:active{transform:scale(.88)}
.u008-btn:focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.u008-btn svg{position:absolute;width:21px;height:21px;fill:none;stroke:currentColor;stroke-width:1.9;stroke-linecap:round;stroke-linejoin:round;transition:opacity .25s var(--ux-ease),transform .5s var(--ux-spring)}
.u008-ok{opacity:0;transform:scale(.4) rotate(-30deg)}
.u008-ok path{stroke-width:2.6;stroke-dasharray:22;stroke-dashoffset:22;transition:stroke-dashoffset .4s var(--ux-ease) .1s}
.u008-btn.is-copied{background:var(--ux-mint);color:var(--ux-accent-ink)}
.u008-btn.is-copied .u008-cp{opacity:0;transform:scale(.4) rotate(30deg)}
.u008-btn.is-copied .u008-ok{opacity:1;transform:none}
.u008-btn.is-copied .u008-ok path{stroke-dashoffset:0}
.msg button.u008-btn{width:28px;height:28px;padding:0;border:0;border-radius:999px;display:grid;place-items:center;
  background:color-mix(in srgb,var(--ux-surface-2) 72%,transparent);color:#b3a98f;
  box-shadow:inset 0 0 0 1px rgba(238,231,215,.10),0 4px 10px -8px rgba(0,0,0,.6);
  -webkit-backdrop-filter:blur(10px);backdrop-filter:blur(10px)}
.msg button.u008-btn:hover{background:color-mix(in srgb,var(--ux-surface-2) 90%,transparent);color:var(--ux-ink)}
.msg button.u008-btn:active{background:color-mix(in srgb,var(--ux-surface-2) 90%,transparent);transform:scale(.88)}
.msg button.u008-btn svg{position:absolute;width:15px;height:15px}
.msg button.u008-btn.is-copied{background:var(--ux-mint);color:var(--ux-accent-ink)}

/* Lucian #436 Delete confirmation · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#436 */
.u436.lx-del{position:fixed;inset:0;width:auto;height:auto;z-index:25;display:none;place-items:center;padding:16px;background:rgba(0,0,0,.62);transition:background-color .26s var(--ux-ease)}
.u436.lx-del.on{display:grid}
.u436.lx-del.is-gone{background-color:rgba(0,0,0,0);pointer-events:none}
.u436 .u436-d{width:296px;max-width:100%;padding:22px 22px 20px;border-radius:20px;background:var(--ux-surface-2);box-shadow:0 0 0 1px var(--ux-line-2),0 28px 56px -24px var(--ux-shadow-strong),0 4px 12px -4px var(--ux-shadow);outline:none;transition:transform .55s cubic-bezier(.3,1.45,.5,1),opacity .3s var(--ux-ease)}
.u436.is-gone .u436-d{transform:translateY(10px) scale(.92);opacity:0;transition:transform .32s cubic-bezier(.5,0,.75,0),opacity .26s var(--ux-ease)}
.u436.is-pre .u436-d{transform:translateY(14px) scale(.9);opacity:0;transition:none}
.u436 .u436-ic{width:60px;height:60px;margin-bottom:16px;border-radius:18px;display:grid;place-items:center;background:color-mix(in srgb,var(--ux-danger) 12%,transparent);color:var(--ux-danger)}
.u436 .u436-ic svg{width:38px;height:38px;overflow:visible;fill:none;stroke:currentColor;stroke-width:1.9;stroke-linecap:round;stroke-linejoin:round}
.u436 .u436-ic .lid{transform-box:view-box;transform-origin:6px 9.5px}
.u436 .u436-ic .bd{transform-box:view-box;transform-origin:16px 27px}
.u436 .u436-ic .doc{opacity:0}
.u436 .u436-ic .doc path{fill:var(--ux-surface);stroke:currentColor;stroke-width:1.5}
.u436.is-del .u436-ic .lid{animation:u436-lid 1.25s cubic-bezier(.3,1.3,.5,1)}
.u436.is-del .u436-ic .doc{animation:u436-doc 1.25s cubic-bezier(.5,0,.6,1)}
.u436.is-del .u436-ic .bd{animation:u436-bd 1.25s ease-out}
.u436.is-del .u436-ic{animation:u436-tile 1.25s ease-out}
@keyframes u436-lid{0%{transform:none}22%,58%{transform:rotate(-38deg)}74%{transform:rotate(7deg)}86%,100%{transform:none}}
@keyframes u436-doc{0%,14%{opacity:0;transform:translateY(-14px) rotate(-8deg)}26%{opacity:1;transform:translateY(-12px) rotate(-4deg)}52%{opacity:1;transform:translateY(9px) rotate(0)}60%,100%{opacity:1;transform:translateY(14px)}}
@keyframes u436-bd{0%,72%{transform:none}80%{transform:scale(1.07,.9)}90%{transform:scale(.97,1.04)}100%{transform:none}}
@keyframes u436-tile{0%,74%{transform:none}80%{transform:translateY(2px)}90%{transform:translateY(-1px)}100%{transform:none}}
.u436 .u436-d h3{margin:0;font-size:17px;font-weight:700;letter-spacing:-.025em}
.u436 .u436-d p{margin:6px 0 20px;font-size:13px;line-height:1.55;color:var(--ux-ink-2)}
.u436 .u436-d p .nm{display:inline-block;max-width:12em;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;vertical-align:bottom;color:var(--ux-ink);font-weight:600}
.u436 .u436-bs{display:flex;gap:8px}
.u436 .u436-bs button{flex:1;height:42px;border:0;border-radius:12px;font-size:14px;font-weight:650;transform:scale(var(--k,1));transition:transform .45s cubic-bezier(.34,1.7,.5,1),background-color .15s,opacity .2s}
.u436 .u436-bs button:active:not([aria-disabled="true"]){--k:.94;transition:transform .1s var(--ux-ease)}
.u436 .u436-no{background:transparent;box-shadow:inset 0 0 0 1px var(--ux-line-2);color:var(--ux-ink)}
.u436 .u436-no:hover:not([aria-disabled="true"]){background:color-mix(in srgb,var(--ux-ink) 6%,transparent)}
.u436 .u436-ok{background:#E5484D;color:#fff;box-shadow:inset 0 1px 0 rgba(255,255,255,.16)}
.u436 .u436-ok:hover:not([aria-disabled="true"]){background:#EC5D61}
.u436 .u436-bs button[aria-disabled="true"]{cursor:default}
.u436 .u436-no[aria-disabled="true"]{opacity:.45}
.u436 .u436-no:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
.u436 .u436-ok:focus-visible{outline:2px solid #FF8A93;outline-offset:2px}
.u436 .u436-live{position:absolute;width:1px;height:1px;overflow:hidden;clip-path:inset(50%);white-space:nowrap}

/* Lucian #091 Offline message queue · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#091 */
.u091.lx-off{position:absolute;top:calc(var(--header-bottom,58px) + 4px);left:12px;right:12px;z-index:13;width:auto;height:auto;display:block;border-radius:0;background:transparent;box-shadow:none;overflow:visible;margin:0}
.u091 .u091-bn{display:grid;grid-template-rows:0fr;flex:none;transition:grid-template-rows .45s var(--ux-ease)}
.u091.lx-off.off .u091-bn,.u091.lx-off.rec .u091-bn,.u091.lx-off.back .u091-bn{grid-template-rows:1fr}
.u091 .u091-bi{min-height:0;overflow:hidden}
.u091 .u091-bc{display:flex;align-items:center;gap:11px;margin:10px 12px 2px;padding:10px 14px 10px 10px;border-radius:17px;background:var(--ux-ink);color:var(--ux-page);transition:background-color .4s,color .4s}
.u091.lx-off.back .u091-bc{background:var(--ux-mint);color:var(--ux-accent-ink)}
.u091 .u091-wf{width:34px;height:34px;flex:none;border-radius:11px;display:grid;place-items:center;background:color-mix(in srgb,currentColor 12%,transparent)}
.u091 .u091-wf svg{width:22px;height:22px;fill:none;stroke:currentColor;stroke-width:2.2;stroke-linecap:round}
.u091 .u091-wf .a{opacity:.25}
.u091.lx-off.off .u091-wf .a{animation:u091-scan 1.8s ease-in-out infinite}
.u091.lx-off.rec .u091-wf .a{animation:u091-scan .9s ease-in-out infinite}
.u091 .u091-wf .a2{animation-delay:.2s!important}
.u091 .u091-wf .a3{animation-delay:.4s!important}
.u091.lx-off.back .u091-wf .a{opacity:1}
@keyframes u091-scan{30%{opacity:1}70%,100%{opacity:.25}}
.u091 .u091-wf .x{stroke-dasharray:24;stroke-dashoffset:0;transition:stroke-dashoffset .45s var(--ux-ease)}
.u091.lx-off.rec .u091-wf .x,.u091.lx-off.back .u091-wf .x{stroke-dashoffset:24}
.u091 .u091-bt b{display:block;font-size:13.5px;font-weight:800;letter-spacing:-.02em}
.u091 .u091-bt small{display:block;margin-top:1px;font-size:12px;font-weight:650;opacity:.72}

/* Lucian #452 AI prompt box · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#452 */
.u452.lx-composer{position:relative;width:100%;height:auto;display:block;padding:0}
.u452.lx-composer .u452-box{position:relative;width:100%;padding:12px 10px 8px 14px;border-radius:24px;background:color-mix(in srgb,var(--ux-surface) var(--composer-a,78%),transparent);-webkit-backdrop-filter:blur(16px) saturate(1.12);backdrop-filter:blur(16px) saturate(1.12);box-shadow:inset 0 1px 0 rgba(255,255,255,.05),0 0 0 1px var(--ux-line-2),0 18px 38px -22px var(--ux-shadow-strong),0 2px 6px -3px var(--ux-shadow);cursor:text;transition:box-shadow .25s var(--ux-ease)}
body.has-bg .u452.lx-composer .u452-box{background:color-mix(in srgb,var(--ux-surface) var(--composer-bg-a,66%),transparent);-webkit-backdrop-filter:blur(18px) saturate(1.2);backdrop-filter:blur(18px) saturate(1.2);box-shadow:inset 0 1px 0 rgba(255,255,255,.08),0 0 0 1px rgba(238,231,215,.16),0 18px 38px -22px var(--ux-shadow-strong),0 2px 6px -3px var(--ux-shadow)}
.u452.lx-composer .u452-box:focus-within{box-shadow:0 0 0 1px color-mix(in srgb,var(--ux-ink) 30%,transparent),0 18px 38px -22px var(--ux-shadow-strong),0 2px 6px -3px var(--ux-shadow)}
.u452.lx-composer .u452-ta{display:block;width:100%;height:24px;margin:0;padding:0 6px 0 0;border:0;resize:none;background:none;outline:none;font-size:15px;line-height:24px;letter-spacing:-.01em;color:var(--ux-ink);overflow-y:hidden;scrollbar-width:none;word-break:break-word;overflow-wrap:anywhere;transition:height .34s cubic-bezier(.3,1.25,.5,1)}
.u452.lx-composer .u452-ta::-webkit-scrollbar{display:none}
.u452.lx-composer .u452-ta::placeholder{color:var(--ux-ink-3);opacity:1}
.u452.lx-composer .u452-ta:focus-visible{outline:none}
.u452.lx-composer .u452-bar{display:flex;align-items:center;gap:4px;min-height:42px;margin:8px 0 0 -6px}
.u452.lx-composer .u452-add{flex:none;width:34px;height:34px;padding:0;border:0;border-radius:50%;display:flex;align-items:center;justify-content:center;background:none;color:var(--ux-ink-2);box-shadow:inset 0 0 0 1px var(--ux-line-2);transition:background-color .2s var(--ux-ease),color .2s var(--ux-ease),box-shadow .2s,transform .45s var(--ux-spring)}
.u452.lx-composer .u452-add:hover{background:var(--ux-surface-2);color:var(--ux-ink)}
.u452.lx-composer .u452-add:active{transform:scale(.92);transition-duration:.2s,.2s,.2s,.1s}
.u452.lx-composer .u452-add svg{width:16px;height:16px;fill:none;stroke:currentColor;stroke-width:2;stroke-linecap:round}
.u452.lx-composer .u452-add:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
.u452.lx-composer .u005-btn{margin-left:auto}
@media (prefers-reduced-motion:reduce){.u452.lx-composer .u452-ta{transition:none}}
</style></head><body>

<div id="bgside"></div>
<div id="bg"></div>

<div id="app">
<canvas id="snowBack" aria-hidden="true"></canvas>
<!-- Lucian UX/UI Prompt #001 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#001 -->
<!-- Lucian UX/UI Prompt #412 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#412 -->
<!-- Lucian UX/UI Prompt #119 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#119 -->
<header>
  <span class="brand-mark" aria-hidden="true"><svg viewBox="0 0 16 16"><path d="M2.2 7.6 13.4 2.6 10.8 13.4 7.4 9.4z"/><path d="M7.4 9.4 13.4 2.6"/></svg></span>
  <b>Drop</b>
  <span id="stat"></span>
  <a id="ledBtn" href="/led" title="灯带控制">灯带</a>
  <button id="bgBtn" title="打开设置" aria-label="打开设置" aria-expanded="false"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 15.5a3.5 3.5 0 1 0 0-7 3.5 3.5 0 0 0 0 7z"/><path d="M19.4 15a1.7 1.7 0 0 0 .34 1.87l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.7 1.7 0 0 0-1.87-.34 1.7 1.7 0 0 0-1.03 1.56V21a2 2 0 1 1-4 0v-.09A1.7 1.7 0 0 0 8.98 19.4a1.7 1.7 0 0 0-1.87.34l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06A1.7 1.7 0 0 0 4.6 15a1.7 1.7 0 0 0-1.56-1.03H3a2 2 0 1 1 0-4h.09A1.7 1.7 0 0 0 4.6 8.98a1.7 1.7 0 0 0-.34-1.87l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06A1.7 1.7 0 0 0 9 4.6h.02A1.7 1.7 0 0 0 10.02 3.04V3a2 2 0 1 1 4 0v.09a1.7 1.7 0 0 0 1.03 1.56 1.7 1.7 0 0 0 1.87-.34l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06A1.7 1.7 0 0 0 19.4 9v.02a1.7 1.7 0 0 0 1.56 1.03H21a2 2 0 1 1 0 4h-.09a1.7 1.7 0 0 0-1.56 1.03z"/></svg>设置</button>
</header>

<!-- Lucian UX/UI Prompt #091 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#091 -->
<div id="offWrap" class="ux u091 lx-off" aria-hidden="true">
  <div class="u091-bn"><div class="u091-bi"><div class="u091-bc" role="status">
    <span class="u091-wf" aria-hidden="true"><svg viewBox="0 0 24 24"><path class="a a3" d="M2.8 9.2a13.2 13.2 0 0 1 18.4 0"/><path class="a a2" d="M5.7 12.4a9 9 0 0 1 12.6 0"/><path class="a" d="M8.6 15.6a4.8 4.8 0 0 1 6.8 0"/><circle cx="12" cy="19" r="1.3" fill="currentColor" stroke="none"/><path class="x" d="M4.5 3.5l15 17"/></svg></span>
    <span class="u091-bt"><b></b><small></small></span>
  </div></div></div>
</div>

<!-- Lucian UX/UI Prompt #078 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#078 -->
<div id="feed">
<!-- Lucian UX/UI Prompt #440 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#440 -->
<div class="ux u440 lx-empty" id="emptyState">
  <div class="u440-ill" aria-hidden="true">
    <svg class="u440-il" viewBox="0 0 160 120">
      <ellipse class="sh" cx="80" cy="116" rx="50" ry="5"/>
      <path class="sp" d="M138 22l1.8 4.4 4.4 1.8-4.4 1.8-1.8 4.4-1.8-4.4-4.4-1.8 4.4-1.8z"/>
      <path class="sp" d="M20 40l1.4 3.4 3.4 1.4-3.4 1.4-1.4 3.4-1.4-3.4-3.4-1.4 3.4-1.4z"/>
      <path class="sp" d="M128 70l1 2.5 2.5 1-2.5 1-1 2.5-1-2.5-2.5-1 2.5-1z"/>
      <g class="fol">
        <path class="bk" d="M28 34a8 8 0 0 1 8-8h22a6 6 0 0 1 4.6 2.2l4.6 5.8H124a8 8 0 0 1 8 8v58a8 8 0 0 1-8 8H36a8 8 0 0 1-8-8z"/>
        <g class="doc"><rect class="p" x="50" y="24" width="60" height="58" rx="6"/><rect class="hd" x="57" y="31" width="20" height="5" rx="2.5"/><rect class="ln" x="57" y="42" width="44" height="3.5" rx="1.75"/><rect class="ln" x="57" y="50" width="36" height="3.5" rx="1.75"/></g>
        <path class="fr" d="M22 56a8 8 0 0 1 8-8h100a8 8 0 0 1 8 8.6l-4.4 44a8 8 0 0 1-8 7.4H34.4a8 8 0 0 1-8-7.4z"/>
        <path class="fh" d="M30 48h100a8 8 0 0 1 8 8.6l-.3 3H22.1l-.1-3.6A8 8 0 0 1 30 48z"/>
      </g>
    </svg>
    <span class="u440-burst"><i style="--a:-60deg;--c:var(--ux-warn)"></i><i style="--a:-25deg;--c:var(--ux-mint)"></i><i style="--a:10deg;--c:var(--ux-accent-2)"></i><i style="--a:45deg;--c:var(--ux-warn)"></i><i style="--a:-95deg;--c:var(--ux-accent)"></i><i style="--a:80deg;--c:var(--ux-mint)"></i></span>
  </div>
  <div class="u440-h"><b></b><b aria-hidden="true"></b></div>
  <p class="u440-desc">任何设备打开这个地址<br>发文字或文件，另一端立刻能看到</p>
  <button type="button" class="u440-go"></button>
  <p class="u440-live" role="status"></p>
</div>
<script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var hs = root.querySelectorAll('.u440-h b'), go = root.querySelector('.u440-go'), live = root.querySelector('.u440-live');
  var T = { empty: '同一个 Wi-Fi 下', done: '文件马上到', create: '选择文件', open: '选择文件' };
  var PLUS = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 5v14M5 12h14"/></svg>';
  hs[0].textContent = T.empty; hs[1].textContent = T.done;
  var done = false;
  function sync() {
    root.classList.toggle('is-done', done);
    hs[0].setAttribute('aria-hidden', done ? 'true' : 'false'); hs[1].setAttribute('aria-hidden', done ? 'false' : 'true');
    go.innerHTML = PLUS + '<span>' + (done ? T.open : T.create) + '</span>';
  }
  go.addEventListener('click', function () {
    if (done) { root.classList.remove('is-done'); void root.offsetWidth; }
    done = true;
    sync();
    live.textContent = '请选择要发送的文件';
    var f = document.getElementById('file');
    if (f) f.click();
  });
  sync();
})();
</script>
</div>

<div id="composer">
  <!-- Lucian UX/UI Prompt #452 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#452 -->
  <div class="ux u452 lx-composer">
    <div class="u452-box" id="composerBox">
      <textarea id="txt" class="u452-ta" rows="1" aria-label="输入文字" placeholder="输入文字，Enter 发送" spellcheck="false"></textarea>
      <div id="bar" class="u452-bar">
        <button id="pick" class="u452-add" type="button" title="发送文件" aria-label="发送文件"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M12 5v14M5 12h14"/></svg></button>
        <!-- Lucian UX/UI Prompt #005 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#005 -->
        <button id="send" class="ux u005-btn" type="button" aria-label="发送" disabled>
          <svg class="u005-rg" viewBox="0 0 50 50" aria-hidden="true"><circle cx="25" cy="25" r="23"/></svg>
          <svg class="u005-pl" viewBox="0 0 28 24" aria-hidden="true"><path d="M1 3 27 12 10 13Z" fill="#fff"/><path d="M10 13 27 12 6 22Z" fill="#FFE9C7"/><path d="M10 13 27 12 12.5 17Z" fill="#FFD28F"/></svg>
          <svg class="u005-ck" viewBox="0 0 20 20" aria-hidden="true"><path d="M4 10.5 8.3 14.5 16 6"/></svg>
        </button>
      </div>
    </div>
  </div>
  <div id="foot"></div>
  <input type="file" id="file" multiple hidden>
</div>
<script>
(function () {
  var root = document.querySelector('.u452.lx-composer');
  if (!root) return;
  var box = root.querySelector('.u452-box'), ta = root.querySelector('.u452-ta'), send = document.getElementById('send');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var LH = 24, MAX = 4 * 24, ready = false;
  function grow() {
    var h0 = ta.offsetHeight;
    ta.style.transition = 'none';
    ta.style.height = '0px';
    var sh = ta.scrollHeight, h = Math.max(LH, Math.min(MAX, sh));
    ta.style.height = h0 + 'px';
    void ta.offsetHeight;
    ta.style.transition = '';
    ta.style.height = h + 'px';
    ta.style.overflowY = sh > MAX ? 'auto' : 'hidden';
  }
  function bump(k) {
    if (rm || !send || !send.animate) return;
    send.animate([{ transform: 'scale(1)' }, { transform: 'scale(' + k + ')', offset: .35 }, { transform: 'scale(1.06)', offset: .7 }, { transform: 'scale(1)' }], { duration: 460, easing: 'ease-out' });
  }
  function sync() {
    var can = !!ta.value.trim();
    if (can && !ready) bump(.86);
    ready = can;
    if (send) send.disabled = !can;
  }
  ta.addEventListener('input', function () { grow(); sync(); });
  box.addEventListener('mousedown', function (e) {
    if (e.target === box) { e.preventDefault(); ta.focus({ preventScroll: true }); }
  });
  window.__composerReset = function () { ta.value = ''; grow(); sync(); };
  window.__composerGrow = grow;
  window.__composerSync = sync;
  sync();
  var comp = document.getElementById('composer');
  function liftUp() { if (comp) document.documentElement.style.setProperty('--composer-h', comp.offsetHeight + 'px'); }
  liftUp();
  if (window.ResizeObserver && comp) new ResizeObserver(liftUp).observe(comp);
  else window.addEventListener('resize', liftUp);
  var hd = document.querySelector('#app header');
  function headBottom() { if (hd) document.documentElement.style.setProperty('--header-bottom', (hd.offsetTop + hd.offsetHeight) + 'px'); }
  headBottom();
  if (window.ResizeObserver && hd) new ResizeObserver(headBottom).observe(hd);
  else window.addEventListener('resize', headBottom);
})();
</script>
</div>
<canvas id="snowFront" aria-hidden="true"></canvas>

<!-- Lucian UX/UI Prompt #005 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#005 -->
<div class="ux u005" id="sendFx" aria-hidden="true">
  <svg class="u005-sky" aria-hidden="true"><defs><mask id="u005-m" maskUnits="userSpaceOnUse" x="-200" y="-200" width="2000" height="2000"><path class="u005-mk" fill="none" stroke="#fff" stroke-width="8" stroke-linecap="round" pathLength="1" stroke-dasharray="1 1" stroke-dashoffset="1"/></mask></defs><path class="u005-tr" mask="url(#u005-m)"/></svg>
</div>
<script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var btn = document.getElementById('send');
  var tr = root.querySelector('.u005-tr'), mk = root.querySelector('.u005-mk'), mask = root.querySelector('mask');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var PLANE = '<svg viewBox="0 0 28 24"><path d="M1 3 27 12 10 13Z" fill="#fff"/><path d="M10 13 27 12 6 22Z" fill="#FFE9C7"/><path d="M10 13 27 12 12.5 17Z" fill="#FFD28F"/><path d="M1 3 27 12 10 13Z" fill="none" stroke="#d8a24a" stroke-width=".8" stroke-linejoin="round"/><path d="M10 13 27 12 6 22Z" fill="none" stroke="#d8a24a" stroke-width=".8" stroke-linejoin="round"/></svg>';
  var mid = 'u005-m' + Math.random().toString(36).slice(2, 8);
  mask.id = mid; tr.setAttribute('mask', 'url(#' + mid + ')');
  var timers = [];
  function clearTimers(){ timers.forEach(clearTimeout); timers = []; }
  function later(fn, ms){ timers.push(setTimeout(fn, ms)); }
  var canPath = window.CSS && CSS.supports && CSS.supports('offset-path', 'path("M0 0L1 1")');
  function route() {
    var b = btn.getBoundingClientRect(), r = root.getBoundingClientRect(), k = root.offsetWidth / (r.width || 1);
    var x = (b.left - r.left + b.width / 2) * k, y = (b.top - r.top + b.height / 2) * k;
    return 'M' + x + ' ' + y + ' C' + (x - 30) + ' ' + (y - 60) + ' ' + (x - 150) + ' ' + (y - 70) + ' ' + (x - 150) + ' ' + (y - 140) +
      ' C' + (x - 150) + ' ' + (y - 205) + ' ' + (x - 70) + ' ' + (y - 215) + ' ' + (x - 60) + ' ' + (y - 165) +
      ' C' + (x - 50) + ' ' + (y - 120) + ' ' + (x - 125) + ' ' + (y - 110) + ' ' + (x - 120) + ' ' + (y - 170) +
      ' C' + (x - 115) + ' ' + (y - 235) + ' ' + (x - 10) + ' ' + (y - 280) + ' ' + (x + 90) + ' ' + (y - 330);
  }
  function fly() {
    clearTimers();
    var d = route(), dur = rm ? 0 : 1500;
    btn.classList.remove('back', 'done');
    void btn.offsetWidth;
    btn.classList.add('fly');
    if (!rm) {
      mask.setAttribute('x', '-200'); mask.setAttribute('y', '-200');
      mask.setAttribute('width', String(window.innerWidth + 400)); mask.setAttribute('height', String(window.innerHeight + 400));
      tr.setAttribute('d', d); mk.setAttribute('d', d); tr.style.opacity = '';
      var old = root.querySelector('.u005-fp'); if (old) old.remove();
      var fp = document.createElement('div'); fp.className = 'u005-fp'; fp.innerHTML = PLANE;
      root.appendChild(fp);
      var ease = 'cubic-bezier(.45,0,.3,1)';
      if (canPath && fp.animate) {
        fp.style.offsetPath = 'path("' + d + '")'; fp.style.offsetRotate = 'auto';
        fp.animate([{ offsetDistance: '0%', transform: 'scale(.75)' }, { offsetDistance: '35%', transform: 'scale(1.25)', offset: 0.35 }, { offsetDistance: '100%', transform: 'scale(.7)' }], { duration: dur, easing: ease, fill: 'forwards' });
      } else if (fp.animate) {
        var p = d.split(/[ MC]+/).filter(Boolean).map(Number);
        fp.animate([{ transform: 'translate(' + (p[0] - 17) + 'px,' + (p[1] - 15) + 'px)' }, { transform: 'translate(' + (p[p.length - 2] - 17) + 'px,' + (p[p.length - 1] - 15) + 'px) rotate(-40deg)' }], { duration: dur, easing: ease, fill: 'forwards' });
      }
      if (mk.animate) mk.animate([{ strokeDashoffset: 1 }, { strokeDashoffset: 0 }], { duration: dur, easing: ease, fill: 'forwards' });
      later(function () { fp.remove(); tr.style.opacity = '0'; }, dur + 80);
    }
    later(function () {
      btn.classList.remove('fly'); btn.classList.add('done');
    }, dur ? dur - 100 : 0);
    later(function () {
      if (!root.isConnected) return;
      btn.classList.remove('done'); btn.classList.add('back');
    }, rm ? 0 : dur + 900);
  }
  window.__sendFly = fly;
})();
</script>

<!-- Lucian UX/UI Prompt #075 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#075 -->
<div class="ux u075 u075-float" id="upRoot">
  <section class="u075-pan" aria-label="上传" aria-hidden="true">
    <button class="u075-hd" type="button" aria-expanded="true" tabindex="-1"><span class="u075-ring" aria-hidden="true"><svg viewBox="0 0 38 38"><circle class="t" cx="19" cy="19" r="16"/><circle class="p" cx="19" cy="19" r="16" pathLength="100"/></svg><i><svg viewBox="0 0 18 18"><path d="M4 9.4l3.2 3.2L14 5.6"/></svg></i></span><span class="u075-ht" aria-live="polite"><b></b><small></small></span><svg class="u075-chev" viewBox="0 0 18 18" aria-hidden="true"><path d="M5 7l4 4 4-4"/></svg></button>
    <div class="u075-body"><ul></ul></div>
  </section>
</div>
<script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var pan = root.querySelector('.u075-pan'), hd = root.querySelector('.u075-hd'), ul = root.querySelector('.u075-body ul');
  var hb = hd.querySelector('b'), hs = hd.querySelector('small');
  var GRADS = ['linear-gradient(140deg,#FF6B8B,#E5484D)','linear-gradient(140deg,#7B61FF,#3D8BFF)','linear-gradient(140deg,#FFB547,#FF7A45)','linear-gradient(140deg,#2FD8A8,#0EA5E9)','linear-gradient(140deg,#F06595,#C2255C)'];
  var files = [], uploadFn = null, doneFn = null, hideTimer = 0, settled = false;
  function fmtSize(n){ if(n<1024) return n+' B'; if(n<1048576) return (n/1024).toFixed(1)+' KB'; if(n<1073741824) return (n/1048576).toFixed(1)+' MB'; return (n/1073741824).toFixed(2)+' GB'; }
  function extOf(name){ var m = /\.([a-z0-9]+)$/i.exec(name || ''); return m ? m[1].toUpperCase().slice(0,4) : 'FILE'; }
  function gradOf(name){ var h = 0; for (var i=0;i<name.length;i++) h = (h*31 + name.charCodeAt(i)) % 9973; return GRADS[h % GRADS.length]; }
  function build(list) {
    ul.innerHTML = '';
    files = list.map(function (file) {
      var li = document.createElement('li');
      li.className = 'u075-f';
      li.innerHTML = '<span class="u075-ic" aria-hidden="true"></span><span class="u075-fx"><b><span></span><small></small></b><span class="u075-bar" role="progressbar" aria-valuemin="0" aria-valuemax="100"><i></i></span></span><span class="u075-st"><svg viewBox="0 0 18 18" aria-hidden="true"><path d="M4 9.4l3.2 3.2L14 5.6"/></svg></span>';
      var ic = li.querySelector('.u075-ic');
      ic.style.setProperty('--c', gradOf(file.name)); ic.textContent = extOf(file.name);
      li.querySelector('b span').textContent = file.name;
      li.querySelector('.u075-bar').setAttribute('aria-label', file.name + ' 进度');
      ul.appendChild(li);
      return { li: li, file: file, p: 0, size: file.size || 0, state: 'up' };
    });
  }
  function paint() {
    var tot = 0, done = 0, active = 0, ok = 0, bad = 0;
    files.forEach(function (f) {
      tot += f.size; done += f.size * f.p;
      f.li.querySelector('.u075-bar').style.setProperty('--p', f.p.toFixed(3));
      f.li.querySelector('.u075-bar').setAttribute('aria-valuenow', Math.round(f.p * 100));
      f.li.querySelector('small').textContent = f.state === 'bad' ? '失败 · ' + Math.round(f.p * 100) + '%' : f.state === 'ok' ? fmtSize(f.size) : Math.round(f.p * 100) + '%';
      if (f.state === 'up') active++;
      if (f.state === 'ok') ok++;
      if (f.state === 'bad') bad++;
    });
    var all = tot ? done / tot : (files.length ? ok / files.length : 0);
    hd.querySelector('.u075-ring').style.setProperty('--p', Math.max(0, Math.min(1, all)).toFixed(3));
    root.classList.toggle('is-done', files.length > 0 && ok === files.length);
    if (files.length && ok === files.length) { hb.textContent = '已上传 ' + ok + ' 个文件'; hs.textContent = '共 ' + fmtSize(tot); }
    else if (active) { hb.textContent = '正在上传 ' + active + ' 个文件'; hs.textContent = Math.round(all * 100) + '%'; }
    else if (bad) { hb.textContent = bad + ' 个文件失败'; hs.textContent = '点右侧按钮重试'; }
    if (active) { settled = false; return; }
    if (files.length && !settled) {
      settled = true;
      if (doneFn) doneFn(ok, bad);
      if (!bad) { clearTimeout(hideTimer); hideTimer = setTimeout(hide, 5000); }
    }
  }
  function syncToastGap() {
    if (root.classList.contains('is-on')) {
      var compEl = document.getElementById('composer');
      var base = (compEl ? compEl.offsetHeight : 136) + 12;
      document.documentElement.style.setProperty('--toast-bottom', (base + pan.offsetHeight + 12) + 'px');
    } else document.documentElement.style.removeProperty('--toast-bottom');
  }
  function hide(){ clearTimeout(hideTimer); root.classList.remove('is-on'); pan.setAttribute('aria-hidden', 'true'); syncToastGap(); }
  function retryBtn(f) {
    var st = f.li.querySelector('.u075-st'), b = document.createElement('button');
    b.type = 'button'; b.className = 'u075-retry'; b.setAttribute('aria-label', '重试 ' + f.file.name);
    b.innerHTML = '<svg viewBox="0 0 16 16" fill="none" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M13 8a5 5 0 1 1-1.5-3.6M13 2.5v2.5h-2.5"/></svg>';
    st.innerHTML = ''; st.appendChild(b);
    b.addEventListener('click', function () {
      st.innerHTML = '<svg viewBox="0 0 18 18" aria-hidden="true"><path d="M4 9.4l3.2 3.2L14 5.6"/></svg>';
      f.li.classList.remove('bad');
      clearTimeout(hideTimer);
      runFile(f);
      hd.focus({ preventScroll: true });
    });
  }
  function runFile(f) {
    f.state = 'up'; f.p = 0; f.li.classList.remove('ok', 'bad');
    paint();
    if (!uploadFn) return;
    uploadFn(f.file, function (p) {
      if (f.state !== 'up') return;
      f.p = Math.max(0, Math.min(1, p));
      paint();
    }).then(function () {
      f.p = 1; f.state = 'ok'; f.li.classList.add('ok');
      paint();
    }).catch(function () {
      f.state = 'bad'; f.li.classList.add('bad');
      retryBtn(f);
      paint();
    });
  }
  function start(list, fn, onDone) {
    clearTimeout(hideTimer);
    uploadFn = fn; doneFn = onDone; settled = false;
    build(list);
    root.classList.add('is-on'); root.classList.remove('is-fold');
    pan.setAttribute('aria-hidden', 'false'); hd.tabIndex = 0; hd.setAttribute('aria-expanded', 'true');
    paint();
    syncToastGap();
    files.forEach(runFile);
  }
  hd.addEventListener('click', function () {
    var fold = !root.classList.contains('is-fold');
    root.classList.toggle('is-fold', fold);
    hd.setAttribute('aria-expanded', String(!fold));
    syncToastGap();
    setTimeout(syncToastGap, 480);
  });
  window.__uploadPanel = { start: start };
})();
</script>

<!-- Lucian UX/UI Prompt #435 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#435 -->
<div class="ux u435 lx-toast" id="toastRoot">
  <section class="u435-rg" aria-label="通知"></section>
</div>
<script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var rg = root.querySelector('.u435-rg');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var T = { close: '关闭' };
  var H = 56, GAP = 8, LIFE = 3200, MAX = 3;
  var toasts = [], open = false, paused = false;

  function layout() {
    var live = toasts.filter(function (t) { return !t.gone; }), n = live.length;
    if (!n) { open = false; paused = false; rg.classList.remove('is-paused'); }
    root.classList.toggle('is-live', n > 0);
    live.forEach(function (t, k) {
      var i = n - 1 - k;
      var y = open ? -i * (H + GAP) : -i * 11, s = open ? 1 : 1 - i * 0.055;
      t.el.style.setProperty('--y', y + 'px');
      t.el.style.setProperty('--s', s.toFixed(3));
      t.el.style.setProperty('--o', i < MAX ? 1 : 0);
      t.el.style.zIndex = String(20 - i);
      t.el.classList.toggle('is-back', !open && i > 0);
    });
    rg.style.height = (open && n > 1 ? n * H + (n - 1) * GAP : H + 20) + 'px';
  }
  function timer(t) {
    clearTimeout(t.tm);
    t.t0 = Date.now();
    if (!paused) t.tm = setTimeout(function () { if (root.isConnected) dismiss(t); }, t.left);
  }
  function bar(t, ms) {
    var pb = t.el.querySelector('.u435-pb');
    pb.innerHTML = '<i style="animation-duration:' + ms + 'ms"></i>';
    t.left = ms;
    timer(t);
  }
  function make(type, text, animate) {
    var el = document.createElement('div');
    el.className = 'u435-t' + (type === 'err' ? ' is-err' : '');
    el.setAttribute('role', type === 'err' ? 'alert' : 'status');
    var icon = type === 'err'
      ? '<path d="M7 7l10 10M17 7 7 17"/>'
      : '<path d="m6 12.5 4 4 8-9"/>';
    el.innerHTML = '<span class="u435-ic" aria-hidden="true"><span class="ok"><svg viewBox="0 0 24 24">' + icon + '</svg></span><span class="bk"><svg viewBox="0 0 24 24"><path d="M9 14 4.5 9.5 9 5"/><path d="M4.5 9.5h9a5.5 5.5 0 0 1 0 11H11"/></svg></span></span>' +
      '<span class="u435-tx"><b></b><b aria-hidden="true"></b></span><button type="button" class="u435-x"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18"/></svg></button><span class="u435-pb" aria-hidden="true"></span>';
    el.querySelector('.u435-tx b').textContent = text;
    el.querySelector('.u435-x').setAttribute('aria-label', T.close);
    var t = { el: el };
    el.querySelector('.u435-x').addEventListener('click', function () { dismiss(t); });
    swipe(t);
    toasts.push(t);
    if (animate && !rm) {
      el.classList.add('is-in');
      el.style.setProperty('--y', '84px'); el.style.setProperty('--s', '.9'); el.style.setProperty('--o', '0');
      el.style.transition = 'none';
      rg.appendChild(el);
      void el.offsetWidth;
      el.style.transition = '';
    } else rg.appendChild(el);
    bar(t, LIFE);
    var live = toasts.filter(function (x) { return !x.gone; });
    if (live.length > MAX) dismiss(live[0], 0, true);
    layout();
    return t;
  }
  function dismiss(t, dir, quiet) {
    if (t.gone) return;
    t.gone = true;
    clearTimeout(t.tm);
    var el = t.el;
    if (el.contains(document.activeElement)) {
      var other = toasts.filter(function (x) { return !x.gone; }).pop();
      if (other) other.el.querySelector('.u435-x').focus({ preventScroll: true });
    }
    el.style.pointerEvents = 'none';
    var done = function () { el.remove(); var i = toasts.indexOf(t); if (i >= 0) toasts.splice(i, 1); };
    layout();
    if (rm || !el.animate) { done(); return; }
    var y = el.style.getPropertyValue('--y') || '0px', s = el.style.getPropertyValue('--s') || '1';
    if (dir) {
      var v = Math.max(1.2, Math.abs(t.v || 0)), dist = 380, dur = Math.max(160, Math.min(320, dist / v));
      el.classList.add('is-drag');
      el.animate([{ transform: 'translate3d(' + (t.dx || 0) + 'px,' + y + ',0) scale(' + s + ')', opacity: 1 }, { transform: 'translate3d(' + dir * dist + 'px,' + y + ',0) scale(' + s + ') rotate(' + dir * 6 + 'deg)', opacity: 0 }], { duration: dur, easing: 'cubic-bezier(.2,.7,.3,1)', fill: 'forwards' }).onfinish = done;
    } else {
      el.animate([{ opacity: quiet ? 0 : 1 }, { transform: 'translate3d(0,calc(' + y + ' + 14px),0) scale(' + (s * 0.94) + ')', opacity: 0 }], { duration: 260, easing: 'cubic-bezier(.4,0,.6,1)', fill: 'forwards' }).onfinish = done;
    }
  }
  function swipe(t) {
    var el = t.el, on = false, x0 = 0, last = [];
    el.addEventListener('pointerdown', function (e) {
      if (e.button !== 0 || e.target.closest('button') || t.gone) return;
      on = true; x0 = e.clientX; t.dx = 0; t.v = 0; last = [[e.clientX, e.timeStamp]];
      el.classList.add('is-drag');
      try { el.setPointerCapture(e.pointerId); } catch (er) {  }
    });
    el.addEventListener('pointermove', function (e) {
      if (!on) return;
      var k = root.getBoundingClientRect().width / root.offsetWidth || 1;
      t.dx = (e.clientX - x0) / k;
      last.push([e.clientX, e.timeStamp]);
      if (last.length > 5) last.shift();
      el.style.setProperty('--x', t.dx.toFixed(1) + 'px');
      el.style.opacity = String(Math.max(0.35, 1 - Math.abs(t.dx) / 320));
    });
    var end = function () {
      if (!on) return;
      on = false;
      var a = last[0], b = last[last.length - 1], k = root.getBoundingClientRect().width / root.offsetWidth || 1;
      t.v = b && a && b[1] > a[1] ? (b[0] - a[0]) / k / (b[1] - a[1]) : 0;
      el.style.opacity = '';
      if (Math.abs(t.dx) > 80 || Math.abs(t.v) > 0.6) { dismiss(t, (Math.abs(t.v) > 0.6 ? t.v : t.dx) > 0 ? 1 : -1); return; }
      el.classList.remove('is-drag');
      el.style.setProperty('--x', '0px');
      t.dx = 0;
    };
    el.addEventListener('pointerup', end);
    el.addEventListener('pointercancel', end);
  }
  function setOpen(v) {
    if (open === v) return;
    open = v;
    paused = v;
    rg.classList.toggle('is-paused', v);
    toasts.forEach(function (t) {
      if (t.gone) return;
      if (v) { clearTimeout(t.tm); t.left = Math.max(500, t.left - (Date.now() - t.t0)); } else timer(t);
    });
    layout();
  }
  var leaveT = 0;
  rg.addEventListener('pointerenter', function () { clearTimeout(leaveT); setOpen(true); });
  rg.addEventListener('pointerleave', function () { clearTimeout(leaveT); leaveT = setTimeout(function () { if (!rg.contains(document.activeElement)) setOpen(false); }, 120); });
  rg.addEventListener('focusin', function () { setOpen(true); });
  rg.addEventListener('focusout', function (e) { if (!rg.contains(e.relatedTarget)) setOpen(false); });
  rg.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    var el = e.target.closest('.u435-t'), t = toasts.filter(function (x) { return x.el === el; })[0];
    if (t && !t.gone) { e.preventDefault(); e.stopPropagation(); dismiss(t); }
  });
  window.__dropToast = function (type, text) {
    if (!text) return;
    make(type === 'err' ? 'err' : 'ok', text, true);
  };
})();
</script>

<!-- Lucian UX/UI Prompt #336 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#336 -->
<div id="bgPanel" class="ux u336 lx-sheet" aria-hidden="true">
  <div class="u336-dim"></div>
  <section class="u336-sh" id="bgSheet" aria-label="设置">
    <div class="u336-hd" id="bgHead">
      <button class="u336-gr" id="bgGrip" type="button" aria-label="调整设置面板高度"></button>
      <b>设置</b>
      <span>背景与外观</span>
      <button id="bgClose" title="关闭" aria-label="关闭">✕</button>
    </div>
    <div id="bgBody"></div>
  </section>
</div>

<!-- Lucian UX/UI Prompt #436 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#436 -->
<div id="delWrap" class="ux u436 lx-del" aria-hidden="true">
  <div class="u436-d" role="alertdialog" tabindex="-1" aria-modal="true">
    <div class="u436-ic" aria-hidden="true"></div>
    <h3>删除这条内容？</h3>
    <p id="delText"></p>
    <div class="u436-bs"><button type="button" class="u436-no">取消</button><button type="button" class="u436-ok">删除</button></div>
  </div>
  <p class="u436-live" role="status"></p>
</div>

<script>
(function () {
  var root = document.getElementById('bgPanel');
  if (!root) return;
  var sh = root.querySelector('.u336-sh'), hd = root.querySelector('.u336-hd'), gr = root.querySelector('.u336-gr'), dim = root.querySelector('.u336-dim');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var NAMES = ['收起', '半屏', '全屏'];
  var DET = [0, 0, 0];
  var y = 0, vy = 0, target = 0, det = 2, raf = 0, last = 0, open = false;
  function calc() {
    var V = window.innerHeight || 600;
    var H = Math.round(V * 0.92);
    sh.style.height = H + 'px';
    DET[2] = 0;
    DET[1] = Math.max(0, Math.round(H - V * 0.55));
    DET[0] = Math.max(0, H - 64);
  }
  function paint() {
    sh.style.transform = 'translateY(' + y.toFixed(1) + 'px)';
    root.style.setProperty('--p', Math.max(0, Math.min(1, (DET[2] - y) / ((DET[2] - DET[1]) || 1))).toFixed(3));
  }
  function label() { gr.setAttribute('aria-label', '调整设置面板高度，当前' + NAMES[det]); }
  function step(now) {
    raf = 0;
    if (!root.isConnected || !open) return;
    var dt = Math.min(0.032, Math.max(0, (now - last) / 1000)); last = now;
    vy += (-320 * (y - target) - 25 * vy) * dt;
    y += vy * dt;
    if (Math.abs(y - target) < 0.3 && Math.abs(vy) < 6) { y = target; vy = 0; paint(); return; }
    paint();
    raf = requestAnimationFrame(step);
  }
  function run() { if (rm) { y = target; vy = 0; paint(); return; } if (!raf) { last = performance.now(); raf = requestAnimationFrame(step); } }
  function snap(d, instant) {
    det = Math.max(0, Math.min(2, d)); target = DET[det]; label();
    if (instant) { if (raf) { cancelAnimationFrame(raf); raf = 0; } y = target; vy = 0; paint(); } else run();
  }
  var on = false, sy = 0, y0 = 0, k = 1, moved = false, hist = [], dragEnd = 0;
  function band(v) { if (v < DET[2]) return DET[2] - (DET[2] - v) * 0.25; if (v > DET[0]) return DET[0] + (v - DET[0]) * 0.25; return v; }
  hd.addEventListener('pointerdown', function (e) {
    if (e.target.closest('button')) return;
    if (e.button !== undefined && e.button !== 0) return;
    on = true; moved = false; var r = root.getBoundingClientRect(); k = root.offsetHeight / (r.height || 1);
    sy = e.clientY; y0 = y; vy = 0; hist = [[performance.now(), y]];
    if (raf) { cancelAnimationFrame(raf); raf = 0; }
    try { hd.setPointerCapture(e.pointerId); } catch (er) {  }
  });
  hd.addEventListener('pointermove', function (e) {
    if (!on) return;
    var raw = y0 + (e.clientY - sy) * k;
    if (Math.abs(raw - y0) > 4) moved = true;
    y = band(raw); paint();
    hist.push([performance.now(), y]); if (hist.length > 6) hist.shift();
  });
  function up() {
    if (!on) return;
    on = false;
    if (!moved) { target = DET[det]; run(); return; }
    dragEnd = performance.now();
    var a = hist[0], b = hist[hist.length - 1], dt = (b[0] - a[0]) / 1000;
    vy = dt > 0.001 ? (b[1] - a[1]) / dt : 0;
    var proj = y + vy * 0.2, best = 0;
    DET.forEach(function (d, i) { if (Math.abs(d - proj) < Math.abs(DET[best] - proj)) best = i; });
    snap(best);
  }
  hd.addEventListener('pointerup', up);
  hd.addEventListener('pointercancel', up);
  gr.addEventListener('click', function () { if (performance.now() - dragEnd < 350) return; snap(det === 2 ? 0 : det + 1); });
  gr.addEventListener('keydown', function (e) {
    if (e.key === 'ArrowUp') { e.preventDefault(); snap(det + 1); }
    if (e.key === 'ArrowDown') { e.preventDefault(); snap(det - 1); }
  });
  var animTimer = 0;
  // 首次打开时面板刚从 display:none 出现，先摆到收起位置画一帧，下一帧再升起，transition 才会生效
  function prepare() {
    clearTimeout(animTimer); animTimer = 0;
    calc();
    root.style.setProperty('--dim-o', '0');
    dim.style.transition = 'none';
    dim.style.opacity = '0';
    y = DET[0] + 64;
    paint();
  }
  function openSheet(done) {
    open = true;
    calc();
    det = 2; target = DET[2]; label();
    if (raf) { cancelAnimationFrame(raf); raf = 0; }
    vy = 0;
    clearTimeout(animTimer); animTimer = 0;
    root.classList.remove('is-closing');
    dim.style.opacity = '';
    dim.style.transition = '';
    if (rm) {
      root.classList.remove('is-anim', 'is-opening');
      y = target; paint();
      if (done) done();
      return;
    }
    root.style.setProperty('--dim-o', '0');
    y = DET[0] + 64;
    root.classList.add('is-anim', 'is-opening');
    paint();
    void sh.offsetWidth;
    root.style.setProperty('--dim-o', '0.35');
    y = target;
    paint();
    animTimer = setTimeout(function () {
      animTimer = 0;
      root.classList.remove('is-anim', 'is-opening');
      if (open) { y = target; vy = 0; paint(); }
      if (done) done();
    }, 470);
  }
  function closeSheet(done) {
    if (!open && !root.classList.contains('is-opening')) { if (done) done(); return; }
    open = false;
    if (raf) { cancelAnimationFrame(raf); raf = 0; }
    vy = 0;
    clearTimeout(animTimer); animTimer = 0;
    root.classList.remove('is-opening');
    if (rm) {
      root.classList.remove('is-anim', 'is-closing');
      if (done) done();
      return;
    }
    root.style.setProperty('--dim-o', '0');
    root.classList.add('is-anim', 'is-closing');
    y = DET[0] + 64; target = y;
    paint();
    animTimer = setTimeout(function () {
      animTimer = 0;
      root.classList.remove('is-anim', 'is-closing');
      root.style.removeProperty('--dim-o');
      if (done) done();
    }, 470);
  }
  window.addEventListener('resize', function () { if (!open) return; calc(); snap(det, true); });
  window.__bgSheet = {
    open: openSheet,
    prepare: prepare,
    close: closeSheet,
    recalc: function () { calc(); snap(det, true); }
  };
  calc(); paint(); label();
})();
</script>
<script>
(function () {
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  function init(root) {
    if (!root || root.__u017) return;
    root.__u017 = true;
    var key = root.getAttribute('data-key') || '';
    var MIN = Number(root.getAttribute('data-min'));
    if (isNaN(MIN)) MIN = 0;
    var MAX = Number(root.getAttribute('data-max'));
    if (isNaN(MAX) || MAX <= MIN) MAX = 100;
    var STEP = Number(root.getAttribute('data-step')) || 1;
    var UNIT = root.getAttribute('data-unit') || '';
    var track = root.querySelector('.u017-track');
    var thumb = root.querySelector('.u017-thumb');
    var bub = root.querySelector('.u017-bub');
    var out = root.querySelector('.u017-val');
    var ticks = Array.prototype.slice.call(root.querySelectorAll('.u017-ticks span'));
    var marks = (root.getAttribute('data-ticks') || '').split(',').map(function (s) { return Number(s.trim()); }).filter(function (n) { return !isNaN(n); });
    if (!marks.length) {
      marks = [0, .25, .5, .75, 1].map(function (p) { return Math.round((MIN + (MAX - MIN) * p) / STEP) * STEP; });
    }
    var v = Number(root.getAttribute('data-value'));
    if (isNaN(v)) v = Math.round(((MIN + MAX) / 2) / STEP) * STEP;
    v = Math.max(MIN, Math.min(MAX, Math.round(v / STEP) * STEP));
    var lastX = 0, lastT = 0, still = 0;
    function fmt(n) { return String(n) + UNIT; }
    function paint() {
      var p = (v - MIN) / (MAX - MIN);
      root.style.setProperty('--v', p.toFixed(4));
      out.textContent = fmt(v);
      thumb.setAttribute('aria-valuemin', String(MIN));
      thumb.setAttribute('aria-valuemax', String(MAX));
      thumb.setAttribute('aria-valuenow', String(v));
      thumb.setAttribute('aria-valuetext', fmt(v));
      ticks.forEach(function (t, i) { t.classList.toggle('on', marks[i] <= v); });
    }
    function notify() { if (window.__onSliderInput) window.__onSliderInput(key, v); }
    function tilt(deg) {
      if (rm) return;
      bub.style.setProperty('--tilt', Math.max(-22, Math.min(22, deg)).toFixed(1) + 'deg');
      clearTimeout(still);
      still = setTimeout(function () { bub.style.setProperty('--tilt', '0deg'); }, 90);
    }
    function snap(nv) { return Math.max(MIN, Math.min(MAX, Math.round(nv / STEP) * STEP)); }
    function fromX(x) {
      var r = track.getBoundingClientRect();
      if (!r.width) return;
      var p = Math.max(0, Math.min(1, (x - r.left) / r.width));
      var nv = snap(MIN + p * (MAX - MIN));
      if (nv === v) return;
      v = nv; paint(); notify();
    }
    track.addEventListener('pointerdown', function (e) {
      if (e.button !== 0) return;
      track.setPointerCapture(e.pointerId);
      root.classList.add('is-drag');
      lastX = e.clientX; lastT = performance.now();
      fromX(e.clientX);
      thumb.focus({ preventScroll: true });
    });
    track.addEventListener('pointermove', function (e) {
      if (!track.hasPointerCapture(e.pointerId)) return;
      var now = performance.now();
      var vel = (e.clientX - lastX) / Math.max(8, now - lastT);
      lastX = e.clientX; lastT = now;
      tilt(-vel * 14);
      fromX(e.clientX);
    });
    function end() { root.classList.remove('is-drag'); bub.style.setProperty('--tilt', '0deg'); }
    track.addEventListener('pointerup', end);
    track.addEventListener('pointercancel', end);
    thumb.addEventListener('keydown', function (e) {
      var d = { ArrowRight: STEP, ArrowUp: STEP, ArrowLeft: -STEP, ArrowDown: -STEP, PageUp: 10 * STEP, PageDown: -10 * STEP }[e.key];
      if (e.key === 'Home') d = MIN - MAX;
      if (e.key === 'End') d = MAX - MIN;
      if (!d) return;
      e.preventDefault();
      var nv = snap(v + d);
      if (nv === v) return;
      v = nv; paint();
      tilt(d > 0 ? -9 : 9);
      notify();
    });
    window.__sliders = window.__sliders || {};
    window.__sliders[key] = {
      get: function () { return v; },
      set: function (nv) { var n = snap(Number(nv)); if (n === v) return; v = n; paint(); }
    };
    paint();
  }
  window.__initSliders = function (scope) {
    var list = (scope || document).querySelectorAll('.u017');
    for (var i = 0; i < list.length; i++) init(list[i]);
  };
  window.__initSliders(document);
})();
</script>
<script>
(function () {
  window.__buildPicker = function (host, onPick) {
    var box = document.createElement('div');
    box.className = 'ux u479 lx-picker';
    box.innerHTML = '<section class="u479-c">' +
      '<div class="u479-sv"><span class="u479-h" role="slider" tabindex="0" aria-label="饱和度和明度"></span></div>' +
      '<div class="u479-hue"><span class="u479-h" role="slider" tabindex="0" aria-label="色相" aria-valuemin="0" aria-valuemax="360"></span></div>' +
      '<div class="u479-row">' +
        '<span class="u479-pv" role="img" aria-label="预览">Aa</span>' +
        '<label class="u479-hx"><span aria-hidden="true">#</span><input type="text" maxlength="7" spellcheck="false" autocomplete="off" aria-label="HEX 颜色值"></label>' +
        '<ul class="u479-sws" aria-label="色板">' +
          '<li><button type="button" class="u479-sw" style="--u479-s:#d8aa5a" data-hex="D8AA5A" aria-label="琥珀 #D8AA5A"></button></li>' +
          '<li><button type="button" class="u479-sw" style="--u479-s:#5aa3d8" data-hex="5AA3D8" aria-label="天空 #5AA3D8"></button></li>' +
          '<li><button type="button" class="u479-sw" style="--u479-s:#5ad873" data-hex="5AD873" aria-label="苔绿 #5AD873"></button></li>' +
          '<li><button type="button" class="u479-sw" style="--u479-s:#d85a8e" data-hex="D85A8E" aria-label="玫瑰 #D85A8E"></button></li>' +
        '</ul>' +
      '</div>' +
    '</section>';
    host.appendChild(box);
    var sv = box.querySelector('.u479-sv'), hue = box.querySelector('.u479-hue');
    var hs = sv.querySelector('.u479-h'), hh = hue.querySelector('.u479-h'), pv = box.querySelector('.u479-pv');
    var hxw = box.querySelector('.u479-hx'), hx = hxw.querySelector('input'), sws = [].slice.call(box.querySelectorAll('.u479-sw'));
    var H = 0, S = 0, V = 0, active = false;
    function hsv2rgb(h, s, v) {
      var f = function (n) { var k = (n + h / 60) % 6; return v - v * s * Math.max(0, Math.min(k, 4 - k, 1)); };
      return [f(5), f(3), f(1)].map(function (x) { return Math.round(x * 255); });
    }
    function rgb2hsv(r, g, b) {
      r /= 255; g /= 255; b /= 255;
      var mx = Math.max(r, g, b), mn = Math.min(r, g, b), d = mx - mn, h = 0;
      if (d) h = mx === r ? ((g - b) / d) % 6 : mx === g ? (b - r) / d + 2 : (r - g) / d + 4;
      return [(h * 60 + 360) % 360, mx ? d / mx : 0, mx];
    }
    function hex(rgb) { return rgb.map(function (x) { return ('0' + x.toString(16)).slice(-2); }).join('').toUpperCase(); }
    function lum(rgb) { var c = rgb.map(function (x) { x /= 255; return x <= 0.03928 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4); }); return 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2]; }
    function draw(fromInput, emit) {
      var rgb = hsv2rgb(H, S, V), h6 = hex(rgb), c = '#' + h6;
      box.style.setProperty('--u479-c', c);
      sv.style.setProperty('--u479-hc', '#' + hex(hsv2rgb(H, 1, 1)));
      hs.style.setProperty('--u479-x', S.toFixed(4)); hs.style.setProperty('--u479-y', (1 - V).toFixed(4));
      hh.style.setProperty('--u479-x', (H / 360).toFixed(4));
      hh.style.setProperty('--u479-c', '#' + hex(hsv2rgb(H, 1, 1)));
      var L = lum(rgb);
      pv.style.setProperty('--u479-fg', (L + 0.05) / 0.05 > 1.05 / (L + 0.05) ? '#16151B' : '#FFFFFF');
      if (!fromInput) hx.value = h6;
      hs.setAttribute('aria-valuetext', '饱和度 ' + Math.round(S * 100) + '%，明度 ' + Math.round(V * 100) + '%');
      hh.setAttribute('aria-valuenow', String(Math.round(H)));
      sws.forEach(function (b) { b.setAttribute('aria-pressed', String(b.dataset.hex === h6)); });
      if (emit && onPick) onPick(rgb, c);
    }
    function setHex(h6, fromInput, silent) {
      var m = /^#?([0-9a-f]{3}|[0-9a-f]{6})$/i.exec(h6);
      if (!m) return false;
      var s = m[1].length === 3 ? m[1].replace(/./g, '$&$&') : m[1];
      var hsv = rgb2hsv(parseInt(s.slice(0, 2), 16), parseInt(s.slice(2, 4), 16), parseInt(s.slice(4, 6), 16));
      if (hsv[1] > 0 && hsv[2] > 0) H = hsv[0];
      S = hsv[1]; V = hsv[2];
      draw(fromInput, !silent);
      return true;
    }
    function dragger(area, handle, apply) {
      var on = false, x0 = 0, y0 = 0;
      function at(e) { var r = area.getBoundingClientRect(); apply(Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)), Math.max(0, Math.min(1, (e.clientY - r.top) / r.height))); draw(false, true); }
      area.addEventListener('pointerdown', function (e) {
        if (e.button !== 0) return;
        on = true; active = true; x0 = e.clientX; y0 = e.clientY;
        handle.classList.add('is-press');
        try { area.setPointerCapture(e.pointerId); } catch (er) {  }
        at(e);
        handle.focus({ preventScroll: true });
        e.preventDefault();
      });
      area.addEventListener('pointermove', function (e) {
        if (!on) return;
        if (Math.abs(e.clientX - x0) + Math.abs(e.clientY - y0) > 3) handle.classList.add('is-drag');
        at(e);
      });
      function end() { if (!on) return; on = false; active = false; handle.classList.remove('is-press', 'is-drag'); }
      area.addEventListener('pointerup', end);
      area.addEventListener('pointercancel', end);
      area.addEventListener('lostpointercapture', end);
    }
    dragger(sv, hs, function (x, y) { S = x; V = 1 - y; });
    dragger(hue, hh, function (x) { H = Math.min(359.9, x * 360); });
    function keys(e, step) {
      var k = e.shiftKey ? 10 : 1, d = { ArrowLeft: [-k, 0], ArrowRight: [k, 0], ArrowUp: [0, k], ArrowDown: [0, -k] }[e.key];
      if (!d && e.key !== 'Home' && e.key !== 'End') return null;
      e.preventDefault();
      return d || (e.key === 'Home' ? [-1000, -1000] : [1000, 1000]);
    }
    hs.addEventListener('keydown', function (e) {
      var d = keys(e); if (!d) return;
      S = Math.max(0, Math.min(1, S + d[0] / 100)); V = Math.max(0, Math.min(1, V + d[1] / 100)); draw(false, true);
    });
    hh.addEventListener('keydown', function (e) {
      var d = keys(e); if (!d) return;
      H = Math.max(0, Math.min(359, H + d[0] + d[1])); draw(false, true);
    });
    hx.addEventListener('input', function () { hxw.classList.remove('is-bad'); if (/^#?[0-9a-f]{6}$/i.test(hx.value.trim())) setHex(hx.value.trim(), true, false); });
    function commit() {
      if (!setHex(hx.value.trim(), false, false)) { hxw.classList.remove('is-bad'); void hxw.offsetWidth; hxw.classList.add('is-bad'); draw(false, false); }
    }
    hx.addEventListener('keydown', function (e) { if (e.key === 'Enter') { e.preventDefault(); commit(); } });
    hx.addEventListener('focus', function () { active = true; });
    hx.addEventListener('blur', function () { active = false; commit(); });
    sws.forEach(function (b) { b.addEventListener('click', function () { setHex(b.dataset.hex, false, false); }); });
    var api = {
      el: box,
      setHex: function (h, silent) { return setHex(h, false, silent !== false); },
      isActive: function () { return active; },
      get: function () { return '#' + hex(hsv2rgb(H, S, V)); }
    };
    setHex('D8A24A', false, true);
    return api;
  };
})();
</script>
<script>
(function () {
  var root = document.getElementById('delWrap');
  if (!root) return;
  var q = function (s) { return root.querySelector(s); };
  var d = q('.u436-d'), ic = q('.u436-ic'), no = q('.u436-no'), ok = q('.u436-ok'), live = q('.u436-live'), p = q('#delText');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var uid = 'u436' + Math.random().toString(36).slice(2, 7);
  d.querySelector('h3').id = uid + 't';
  if (!p.id) p.id = uid + 'p';
  d.setAttribute('aria-labelledby', uid + 't'); d.setAttribute('aria-describedby', p.id);
  ic.innerHTML = '<svg viewBox="0 0 32 32"><defs><clipPath id="' + uid + 'c"><rect x="-10" y="-30" width="52" height="40.5"/></clipPath></defs>' +
    '<g clip-path="url(#' + uid + 'c)"><g class="doc"><path d="M12.5 -1.5h5l3 3v8h-8z"/><path d="M14.5 3.5h3.5M14.5 6h3.5" stroke-width="1.2"/></g></g>' +
    '<g class="lid"><path d="M5.5 9.5h21"/><path d="M12.5 9V7a1.5 1.5 0 0 1 1.5-1.5h4A1.5 1.5 0 0 1 19.5 7v2"/></g>' +
    '<g class="bd"><path d="M8 10.5l1.3 14.6a2.4 2.4 0 0 0 2.4 2.2h8.6a2.4 2.4 0 0 0 2.4-2.2L24 10.5"/><path d="M13.5 15v7.5M18.5 15v7.5"/></g></svg>';
  var busy = false, timers = [], trigger = null, confirmFn = null, isOpen = false;
  function later(fn, ms) { timers.push(setTimeout(function () { if (root.isConnected) fn(); }, ms)); }
  function clearTimers() { timers.forEach(clearTimeout); timers = []; }
  function lock(v) { [ok, no].forEach(function (b) { if (v) b.setAttribute('aria-disabled', 'true'); else b.removeAttribute('aria-disabled'); }); }
  function closeThenReturn() {
    root.classList.add('is-gone');
    later(function () {
      root.classList.remove('on', 'is-gone', 'is-del', 'is-pre');
      root.setAttribute('aria-hidden', 'true');
      busy = false; isOpen = false;
      lock(false);
      live.textContent = '';
      var t = trigger;
      trigger = null; confirmFn = null;
      if (t && t.isConnected) setTimeout(function () { if (t.isConnected) t.focus({ preventScroll: true }); }, 50);
    }, rm ? 20 : 340);
  }
  function cancel() {
    if (busy || !isOpen) return;
    busy = true;
    lock(true);
    closeThenReturn();
  }
  no.addEventListener('click', function () { cancel(); });
  ok.addEventListener('click', function () {
    if (busy || !isOpen) return;
    busy = true;
    lock(true);
    root.classList.add('is-del');
    later(function () {
      live.textContent = '已删除';
      var fn = confirmFn;
      Promise.resolve(fn ? fn() : null).then(function () {
        closeThenReturn();
      }, function () {
        closeThenReturn();
      });
    }, rm ? 200 : 1350);
  });
  root.addEventListener('click', function (e) { if (e.target === root) cancel(); });
  root.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && !busy && isOpen) { e.preventDefault(); e.stopPropagation(); cancel(); return; }
    if (e.key === 'Tab' && d.contains(document.activeElement)) {
      var a = document.activeElement;
      if (e.shiftKey && a === no) { e.preventDefault(); ok.focus({ preventScroll: true }); }
      else if (!e.shiftKey && a === ok) { e.preventDefault(); no.focus({ preventScroll: true }); }
    }
  });
  window.__askDelete = function (label, onConfirm, fromEl) {
    if (isOpen) return;
    clearTimers();
    trigger = fromEl || document.activeElement;
    confirmFn = onConfirm;
    p.innerHTML = '将删除“<span class="nm"></span>”，此操作无法撤销。';
    p.querySelector('.nm').textContent = label || '这条内容';
    busy = false; isOpen = true;
    lock(false);
    live.textContent = '';
    root.classList.remove('is-gone', 'is-del', 'is-pre');
    root.classList.add('on');
    root.setAttribute('aria-hidden', 'false');
    root.classList.add('is-pre');
    void d.offsetWidth;
    root.classList.remove('is-pre');
    d.focus({ preventScroll: true });
  };
})();
</script>
<script>
// 下雪：后层在内容后面、透过玻璃顶栏/输入框能看到；前层是少量虚化光斑
(function () {
  var back = document.getElementById('snowBack');
  var front = document.getElementById('snowFront');
  if (!back || !front) return;
  var mq = window.matchMedia ? window.matchMedia('(prefers-reduced-motion: reduce)') : null;
  var reduce = !!(mq && mq.matches);
  var level = 0, running = false, raf = 0, last = 0, resizeTimer = 0;
  var W = 0, H = 0, FW = 0, FH = 0, dpr = 1;
  var bctx = back.getContext('2d'), fctx = front.getContext('2d');
  var flakes = [], alphaK = 1, sprites = null;

  function makeSprite(size, stops) {
    var c = document.createElement('canvas');
    c.width = size; c.height = size;
    var x = c.getContext('2d');
    var g = x.createRadialGradient(size / 2, size / 2, 0, size / 2, size / 2, size / 2);
    for (var i = 0; i < stops.length; i++) g.addColorStop(stops[i][0], stops[i][1]);
    x.fillStyle = g;
    x.fillRect(0, 0, size, size);
    return c;
  }
  function ensureSprites() {
    if (sprites) return;
    sprites = {
      dot: makeSprite(16, [[0, 'rgba(240,246,255,1)'], [0.35, 'rgba(236,244,255,.9)'], [0.7, 'rgba(230,240,255,.25)'], [1, 'rgba(230,240,255,0)']]),
      soft: makeSprite(32, [[0, 'rgba(240,246,255,.9)'], [0.4, 'rgba(236,244,255,.45)'], [0.75, 'rgba(230,240,255,.12)'], [1, 'rgba(230,240,255,0)']]),
      bokeh: makeSprite(64, [[0, 'rgba(238,245,255,.55)'], [0.45, 'rgba(232,241,255,.3)'], [0.8, 'rgba(228,238,255,.08)'], [1, 'rgba(228,238,255,0)']])
    };
  }
  function rnd(a, b) { return a + Math.random() * (b - a); }
  function maxCounts() {
    var bw = back.clientWidth || W || 760;
    var fw = window.innerWidth || FW || 760;
    return {
      back: Math.max(16, Math.min(90, Math.round(bw * 0.11))),
      front: Math.max(3, Math.min(12, Math.round(fw * 0.01)))
    };
  }
  function targetCounts() {
    var m = maxCounts(), k = Math.max(0, Math.min(100, level)) / 100;
    return { back: Math.round(m.back * k), front: Math.round(m.front * k) };
  }
  function makeFlake(layer) {
    if (layer === 'front') {
      return {
        layer: 'front',
        x: rnd(0, FW || window.innerWidth || 760),
        y: rnd(0, FH || window.innerHeight || 600),
        r: rnd(4, 11), a: rnd(0.07, 0.20), vy: rnd(38, 76), vx: rnd(-6, 6),
        sw: rnd(14, 34), fr: rnd(0.25, 0.7), ph: rnd(0, Math.PI * 2), sp: 'bokeh'
      };
    }
    var big = Math.random() < 0.35;
    return {
      layer: 'back',
      x: rnd(0, W || back.clientWidth || 760),
      y: rnd(0, H || window.innerHeight || 600),
      r: big ? rnd(1.8, 3.2) : rnd(0.8, 1.9),
      a: big ? rnd(0.22, 0.5) : rnd(0.38, 0.8),
      vy: big ? rnd(24, 46) : rnd(14, 34), vx: rnd(-4, 4),
      sw: rnd(6, 20), fr: rnd(0.4, 1.1), ph: rnd(0, Math.PI * 2),
      sp: big ? 'soft' : 'dot'
    };
  }
  function syncCounts() {
    if (!sprites || reduce || level <= 0) return;
    var t = targetCounts(), nb = 0, nf = 0, i;
    for (i = 0; i < flakes.length; i++) {
      if (flakes[i].layer === 'front') nf++; else nb++;
    }
    for (i = nb; i < t.back; i++) flakes.push(makeFlake('back'));
    for (i = nf; i < t.front; i++) flakes.push(makeFlake('front'));
    var keep = [], db = Math.max(0, nb - t.back), df = Math.max(0, nf - t.front);
    for (i = 0; i < flakes.length; i++) {
      var f = flakes[i];
      if (f.layer === 'back' && db > 0) { db--; continue; }
      if (f.layer === 'front' && df > 0) { df--; continue; }
      keep.push(f);
    }
    flakes = keep;
    alphaK = 0.55 + 0.45 * (level / 100);
  }
  function sizeCanvas(cv, w, h) {
    cv.width = Math.max(1, Math.round(w * dpr));
    cv.height = Math.max(1, Math.round(h * dpr));
  }
  function resize() {
    dpr = Math.min(2, window.devicePixelRatio || 1);
    W = Math.max(1, back.clientWidth || 1);
    H = Math.max(1, back.clientHeight || window.innerHeight || 1);
    FW = Math.max(1, window.innerWidth || W);
    FH = Math.max(1, window.innerHeight || H);
    sizeCanvas(back, W, H);
    sizeCanvas(front, FW, FH);
    bctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    fctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    flakes = [];
    if (level > 0 && !reduce) { ensureSprites(); syncCounts(); }
  }
  function clearAll() {
    bctx.setTransform(1, 0, 0, 1, 0, 0);
    fctx.setTransform(1, 0, 0, 1, 0, 0);
    bctx.clearRect(0, 0, back.width, back.height);
    fctx.clearRect(0, 0, front.width, front.height);
    bctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    fctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  }
  function draw(t, dt) {
    bctx.clearRect(0, 0, W, H);
    fctx.clearRect(0, 0, FW, FH);
    var wind = Math.sin(t * 0.00025) * 6 + Math.sin(t * 0.0007 + 1.3) * 3;
    for (var i = 0; i < flakes.length; i++) {
      var f = flakes[i];
      var sway = Math.sin(t * 0.001 * f.fr + f.ph) * f.sw;
      f.x += (f.vx + wind * (f.layer === 'front' ? 1.6 : 1) + sway) * dt;
      f.y += f.vy * dt;
      var w = f.layer === 'front' ? FW : W, h = f.layer === 'front' ? FH : H;
      if (f.y - f.r * 4 > h + 8) { f.y = -f.r * 4 - Math.random() * 40; f.x = rnd(0, w); }
      if (f.x < -f.r * 4 - 8) f.x = w + f.r * 4 + 8;
      if (f.x > w + f.r * 4 + 8) f.x = -f.r * 4 - 8;
      var sp = sprites[f.sp];
      var size = f.r * (f.sp === 'bokeh' ? 5 : (f.sp === 'soft' ? 4.4 : 5.2));
      var ctx = f.layer === 'front' ? fctx : bctx;
      ctx.globalAlpha = f.a * alphaK;
      ctx.drawImage(sp, f.x - size / 2, f.y - size / 2, size, size);
    }
    bctx.globalAlpha = 1;
    fctx.globalAlpha = 1;
  }
  function tick(now) {
    raf = 0;
    if (!running) return;
    var dt = last ? Math.min(0.05, Math.max(0, (now - last) / 1000)) : 0;
    last = now;
    draw(now, dt);
    raf = requestAnimationFrame(tick);
  }
  function start() {
    if (running || reduce || level <= 0 || document.hidden) return;
    ensureSprites();
    if (!W) resize();
    running = true;
    last = 0;
    if (!raf) raf = requestAnimationFrame(tick);
  }
  function stop() {
    running = false;
    if (raf) { cancelAnimationFrame(raf); raf = 0; }
    clearAll();
  }
  window.__snowApply = function (v) {
    level = Math.max(0, Math.min(100, Number(v) || 0));
    if (reduce || level <= 0) { stop(); return; }
    ensureSprites();
    if (!W) resize(); else syncCounts();
    if (document.hidden) {
      running = false;
      if (raf) { cancelAnimationFrame(raf); raf = 0; }
      clearAll();
      return;
    }
    start();
  };
  window.addEventListener('resize', function () {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(function () {
      resize();
      if (level > 0 && !reduce) { if (document.hidden) clearAll(); else start(); }
    }, 150);
  });
  document.addEventListener('visibilitychange', function () {
    if (document.hidden) {
      running = false;
      if (raf) { cancelAnimationFrame(raf); raf = 0; }
    } else if (level > 0 && !reduce) {
      start();
    }
  });
  if (mq) {
    var onMq = function () {
      reduce = mq.matches;
      if (reduce) stop();
      else if (level > 0) window.__snowApply(level);
    };
    if (mq.addEventListener) mq.addEventListener('change', onMq);
    else if (mq.addListener) mq.addListener(onMq);
  }
})();
</script>
<script>
const feed = document.getElementById('feed');
const txt  = document.getElementById('txt');
const send = document.getElementById('send');
const pick = document.getElementById('pick');
const file = document.getElementById('file');
const stat = document.getElementById('stat');
const foot = document.getElementById('foot');
const emptyEl = document.getElementById('emptyState');
let lastJSON = '';
// 是否停在底部：用户往上翻看旧消息时为 false，新消息就不会把视图拽回底部
let stickBottom = true;
function nearBottom(){ return feed.scrollHeight - feed.scrollTop - feed.clientHeight < 60; }
feed.addEventListener('scroll', ()=>{ stickBottom = nearBottom(); }, {passive:true});
if (window.ResizeObserver) {
  const composerEl = document.getElementById('composer');
  if (composerEl) new ResizeObserver(()=>{ if (stickBottom) feed.scrollTop = feed.scrollHeight; }).observe(composerEl);
}

// 每台设备一个固定标识，用来判断哪条是自己发的（自己发的靠右）
const UID = (function(){
  try{
    let u = localStorage.getItem('lansend_uid');
    if(!u){
      u = Math.random().toString(36).slice(2,10) + Date.now().toString(36);
      localStorage.setItem('lansend_uid', u);
    }
    return u;
  }catch(e){ return 'tmp' + Math.random().toString(36).slice(2,10); }
})();

// 气泡上显示"哪台设备发的"：按 UA 猜一个 OS · 浏览器，猜不出就用设备标识兜底
function deviceName(){
  const ua = navigator.userAgent;
  const os = /iPhone/.test(ua) ? 'iPhone' : /iPad/.test(ua) ? 'iPad' : /Android/.test(ua) ? 'Android'
    : /Windows/.test(ua) ? 'Windows' : /Mac OS X/.test(ua) ? 'Mac' : '其他设备';
  const br = /MicroMessenger/.test(ua) ? '微信' : /Edg\//.test(ua) ? 'Edge'
    : /Chrome\//.test(ua) ? 'Chrome' : /Safari\//.test(ua) ? 'Safari'
    : /Firefox\//.test(ua) ? 'Firefox' : '浏览器';
  return os + ' · ' + br;
}
const DEVICE = deviceName();

// 离线文字队列：服务器断开时先保存在本机，恢复后按顺序补发
const QKEY = 'lansend_queue_v1';
const QMAX = 200, QMAXCHARS = 200000;
let pendingQueue = loadQueue();
let lastItems = [];
let flushingQueue = false;
function loadQueue(){
  try{
    const a = JSON.parse(localStorage.getItem(QKEY) || '[]');
    if(!Array.isArray(a)) return [];
    return a.filter(x => x && x.kind === 'text' && typeof x.content === 'string' && x.cid);
  }catch(e){ return []; }
}
function saveQueue(){
  try{ localStorage.setItem(QKEY, JSON.stringify(pendingQueue)); }
  catch(e){ toast('待发送队列保存失败', 'err'); }
}
function newCID(){
  try{ if (window.crypto && crypto.randomUUID) return crypto.randomUUID().replace(/-/g,''); }catch(e){}
  return (Date.now().toString(36) + Math.random().toString(36).slice(2,10) + Math.random().toString(36).slice(2,10)).slice(0,64);
}
function queueChars(){ let n = 0; for(const q of pendingQueue) n += q.content.length; return n; }
function enqueueText(v, cid){
  if (pendingQueue.length >= QMAX || queueChars() + v.length > QMAXCHARS){
    toast('待发送消息太多，请先恢复连接', 'err');
    return false;
  }
  pendingQueue.push({cid: cid || newCID(), kind:'text', content:v, uid:UID, dev:DEVICE, createdAt:Date.now()});
  saveQueue();
  return true;
}
function postText(v, cid){
  return fetch('/text', {method:'POST', headers:{'Content-Type':'application/x-www-form-urlencoded'},
    body:'text='+encodeURIComponent(v)+'&uid='+encodeURIComponent(UID)+'&dev='+encodeURIComponent(DEVICE)+'&cid='+encodeURIComponent(cid)});
}

function toast(m, type){ if (window.__dropToast) window.__dropToast(type || 'ok', m); }

txt.addEventListener('keydown', e=>{ if (e.key==='Enter' && !e.shiftKey && !e.isComposing){ e.preventDefault(); doSend(); } });

async function doSend(){
  const v = txt.value.trim(); if(!v) return;
  txt.value='';
  if (window.__composerReset) window.__composerReset(); else send.disabled=true;
  stickBottom = true;   // 自己发东西时回到最新
  const cid = newCID();
  if (netOffline || pendingQueue.length){
    if (enqueueText(v, cid)){
      render(lastItems);
      if (netOffline) setOfflineBanner(); else flushQueue();
    }
    return;
  }
  try {
    const r = await postText(v, cid);
    if (!r.ok) throw new Error('HTTP ' + r.status);
    if (window.__sendFly) window.__sendFly();
    await refresh(true);
  } catch(e){
    if (enqueueText(v, cid)){
      markOffline();
      render(lastItems);
    }
  }
}

send.onclick = doSend;
pick.onclick = ()=> file.click();

// 逐文件 XHR 上传，进度交给 #075 面板展示
function xhrUpload(f, onProgress){
  return new Promise((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open('POST', '/upload');
    xhr.upload.onprogress = e => { if (e.lengthComputable && e.total > 0) onProgress(e.loaded / e.total); };
    xhr.onload = () => {
      if (xhr.status >= 200 && xhr.status < 400){ onProgress(1); resolve(); }
      else reject(new Error('HTTP ' + xhr.status));
    };
    xhr.onerror = () => reject(new Error('网络错误'));
    xhr.onabort = () => reject(new Error('已取消'));
    const fd = new FormData();
    fd.append('files', f);
    fd.append('uid', UID);
    fd.append('dev', DEVICE);
    xhr.send(fd);
  });
}
function upload(inp){
  if (!inp.files.length) return;
  const files = Array.from(inp.files);
  inp.value = '';
  stickBottom = true;   // 自己发文件时回到最新
  if (!window.__uploadPanel) return;
  window.__uploadPanel.start(files, xhrUpload, (ok, bad) => {
    refresh(true);
    if (bad) toast(bad + ' 个文件上传失败', 'err');
    else toast('已发送 ' + ok + ' 个文件');
  });
}
file.onchange = ()=> upload(file);

function el(tag, cls, text){ const n=document.createElement(tag); if(cls) n.className=cls;
  if(text!=null) n.textContent=text; return n; }

let seenMsgIds = new Set(), firstMsgRender = true;
function render(items){
  const prevTop = feed.scrollTop;
  const wasBottom = stickBottom;
  const isFirst = firstMsgRender;
  firstMsgRender = false;
  const prevSeen = seenMsgIds, nextSeen = new Set();
  feed.innerHTML = '';
  if(!items.length && !pendingQueue.length){
    seenMsgIds = nextSeen;
    feed.replaceChildren(emptyEl); return;
  }
  for(const it of items){
    const mine = !!it.uid && it.uid === UID;
    if(it.id != null) nextSeen.add(it.id);
    const m = el('div','msg '+(it.kind==='text'?'text':'file')+(mine?' me':''));
    const bub = el('div','bub');
    if(it.kind==='text'){
      const body = it.content && it.content.length ? it.content : '（内容为空）';
      bub.appendChild(el('div','txt', body));
    } else {
      const row = el('div','file-row');
      const fic = el('span','fic');
      fic.setAttribute('aria-hidden','true');
      fic.innerHTML = '<svg viewBox="0 0 24 24" aria-hidden="true"><path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/></svg>';
      const fm = el('span','fmeta');
      fm.appendChild(el('b','fname', it.name));
      fm.appendChild(el('span','fsub', fmtSize(it.size)));
      row.appendChild(fic); row.appendChild(fm);
      bub.appendChild(row);
    }
    const meta = el('div','meta');
    if(!mine) meta.appendChild(el('span','who', it.dev || (it.uid === 'mcp' ? 'AI (MCP)' : it.uid ? '设备 '+it.uid.slice(0,4) : '未知设备')));
    meta.appendChild(el('span','t', when(it.age||0)));
    bub.appendChild(meta);
    m.appendChild(bub);

    const acts = el('div','acts');
    if(it.kind==='text'){
      const b = el('button','u008-btn');
      b.type = 'button';
      b.setAttribute('aria-label','复制文字');
      b.innerHTML = '<svg class="u008-cp" viewBox="0 0 24 24" aria-hidden="true"><rect x="8.5" y="8.5" width="11" height="11" rx="2.5"/><path d="M15.5 8.5V6.5a2 2 0 0 0-2-2h-7a2 2 0 0 0-2 2v7a2 2 0 0 0 2 2h2"/></svg><svg class="u008-ok" viewBox="0 0 24 24" aria-hidden="true"><path d="M5.5 12.5l4.2 4.2L18.5 8"/></svg>';
      b.onclick = ()=> copy(it.content || '', b);
      acts.appendChild(b);
    } else {
      const a = el('a',null,'下载'); a.href='/f/'+it.id; a.setAttribute('download', it.name);
      acts.appendChild(a);
    }
    const d = el('button',null,'删除');
    d.onclick = ()=>{
      const label = it.kind === 'text' ? ((it.content || '').trim() || '（空消息）') : it.name;
      window.__askDelete(label, async ()=>{
        try { await fetch('/del/'+it.id,{method:'POST'}); } catch(e){ toast('删除失败','err'); }
        await refresh(true);
      }, d);
    };
    acts.appendChild(d);
    m.appendChild(acts);
    if(!isFirst && it.id != null && !prevSeen.has(it.id)){
      m.classList.add('in');
      m.addEventListener('animationend', ()=> m.classList.remove('in'), {once:true});
    }
    feed.appendChild(m);
  }
  for(const q of pendingQueue){
    const m = el('div','msg text me pending');
    const bub = el('div','bub');
    bub.appendChild(el('div','txt', q.content));
    const meta = el('div','meta');
    const pend = el('span','pend','待发送');
    pend.title = '服务器恢复后自动发送';
    meta.appendChild(pend);
    bub.appendChild(meta);
    m.appendChild(bub);
    const acts = el('div','acts');
    const c = el('button',null,'取消');
    c.type = 'button';
    c.setAttribute('aria-label','取消待发送消息');
    c.onclick = ()=>{
      pendingQueue = pendingQueue.filter(x => x.cid !== q.cid);
      saveQueue();
      render(lastItems);
      if (netOffline) setOfflineBanner();
    };
    acts.appendChild(c);
    m.appendChild(acts);
    feed.appendChild(m);
  }
  seenMsgIds = nextSeen;
  // 停在底部就跟到底；往上翻着看旧消息时停在原处，不被新消息拽回去
  if (wasBottom) feed.scrollTop = feed.scrollHeight;
  else feed.scrollTop = Math.min(prevTop, feed.scrollHeight - feed.clientHeight);
}

function fmtSize(n){ if(n<1024) return n+' B'; if(n<1048576) return (n/1024).toFixed(1)+' KB';
  if(n<1073741824) return (n/1048576).toFixed(1)+' MB'; return (n/1073741824).toFixed(2)+' GB'; }

function when(age){ if(age<60) return '刚刚'; if(age<3600) return Math.floor(age/60)+' 分钟前';
  if(age<86400) return Math.floor(age/3600)+' 小时前'; return Math.floor(age/86400)+' 天前'; }

async function copy(text, btn){
  let ok = false;
  try { await navigator.clipboard.writeText(text); ok = true; }
  catch(e){
    const ta=document.createElement('textarea'); ta.value=text; ta.style.position='fixed';
    ta.style.opacity='0'; document.body.appendChild(ta); ta.select();
    try{ ok = document.execCommand('copy'); } catch(_){ ok = false; }
    document.body.removeChild(ta);
  }
  if (!ok){ toast('请长按选择复制', 'err'); return; }
  if (!btn) return;
  btn.classList.remove('is-copied');
  void btn.offsetWidth;
  btn.classList.add('is-copied');
  clearTimeout(btn.__copyT);
  btn.__copyT = setTimeout(()=>{ if (btn.isConnected) btn.classList.remove('is-copied'); }, 1600);
}

let netOffline = false, netBackTimer = 0, lastOffSub = '';
function netBanner(state, title, sub){
  const w = document.getElementById('offWrap');
  if (!w) return;
  w.classList.remove('off','rec','back');
  if (state) w.classList.add(state);
  w.setAttribute('aria-hidden', state ? 'false' : 'true');
  w.querySelector('.u091-bt b').textContent = title || '';
  w.querySelector('.u091-bt small').textContent = sub || '';
}
function setOfflineBanner(){
  const sub = pendingQueue.length ? ('已保存 ' + pendingQueue.length + ' 条，恢复后自动发送') : '正在重试…';
  if (sub !== lastOffSub){
    lastOffSub = sub;
    netBanner('off','连接断开', sub);
  }
}
function markOffline(){
  stat.textContent = '';
  if (!netOffline){
    netOffline = true;
    clearTimeout(netBackTimer); netBackTimer = 0;
    lastOffSub = '';
  }
  setOfflineBanner();
}
function showBack(title, sub){
  netBanner('back', title || '已重新连接', sub || '连接已恢复');
  clearTimeout(netBackTimer); netBackTimer = 0;
  if (!pendingQueue.length){
    netBackTimer = setTimeout(()=>{ netBanner(''); netBackTimer = 0; }, 1400);
  }
}
async function flushQueue(){
  if (flushingQueue || !pendingQueue.length || netOffline) return;
  flushingQueue = true;
  try {
    while (pendingQueue.length && !netOffline){
      const q = pendingQueue[0];
      try {
        const r = await postText(q.content, q.cid);
        if (!r.ok) throw new Error('HTTP ' + r.status);
      } catch(e){
        markOffline();
        break;
      }
      pendingQueue.shift();
      saveQueue();
      if (pendingQueue.length) showBack('正在发送', pendingQueue.length + ' 条待发送');
      render(lastItems);
    }
    if (!pendingQueue.length){
      showBack('已重新连接', '连接已恢复');
      await refresh(true);
    } else if (!netOffline){
      await refresh(true);
    }
  } finally { flushingQueue = false; }
}
async function refresh(force){
  try{
    const r = await fetch('/api/items', {cache:'no-store'});
    const j = await r.json();
    lastItems = j.items || [];
    if (window.__bgReady && j.bg) bgAdopt(j.bg);
    const s = JSON.stringify(j.items);
    if (stat.textContent !== '上传中…') stat.textContent = '';
    if (netOffline){
      netOffline = false;
      lastOffSub = '';
      showBack('已重新连接', pendingQueue.length ? ('正在发送 ' + pendingQueue.length + ' 条') : '连接已恢复');
    }
    foot.textContent = '已用 '+j.used+' · 剩余 '+j.free+(j.days > 0 ? (' · 超过 '+j.days+' 天自动清理') : ' · 不自动清理');
    if(force || s !== lastJSON){
      lastJSON = s;
      render(j.items);
    }
    if (pendingQueue.length && !flushingQueue) flushQueue();
  }catch(e){
    markOffline();
    if (pendingQueue.length && !feed.querySelector('.msg.pending')) render(lastItems);
  }
}

setInterval(()=>refresh(false), 3000);
refresh(true);

// ---------- 背景 ----------
const bgEl    = document.getElementById('bg');
const bgSide  = document.getElementById('bgside');
const bgBtn   = document.getElementById('bgBtn');
const bgPanel = document.getElementById('bgPanel');
const bgBody  = document.getElementById('bgBody');
const bgClose = document.getElementById('bgClose');

const BG_PRESETS = [
  {id:'warm',     name:'暖夜', css:'linear-gradient(160deg,#2a2418,#141209)'},
  {id:'graphite', name:'石墨', css:'linear-gradient(160deg,#252b32,#0f1216)'},
  {id:'indigo',   name:'靛蓝', css:'linear-gradient(160deg,#202b4f,#0c1020)'},
  {id:'moss',     name:'苔绿', css:'linear-gradient(160deg,#1a2b1f,#0b130e)'},
  {id:'clay',     name:'赤陶', css:'linear-gradient(160deg,#33201a,#140c09)'},
  {id:'black',    name:'纯黑', css:'#000000'}
];
const BG_IMG = ['jpg','jpeg','png','gif','webp','avif','bmp'];
const BG_VID = ['mp4','webm','ogv','mov'];

const BG_DEFAULT = {type:'preset', value:'warm', kind:'image', fit:'auto', blur:0, scrim:40, bubbleA:62, bubbleB:0, headerA:74, composerA:78, edgeBlur:18, snow:50, theme:'auto', themeColor:'#d8a24a'};
let bg = Object.assign({}, BG_DEFAULT);
try { const raw = localStorage.getItem('lansend_bg'); if (raw) Object.assign(bg, JSON.parse(raw)); } catch(e){}
let bgVideo = null, bgImage = null, bgVeil = null;
let bgPushTimer = null, bgPushing = false, bgIgnoreUntil = 0, bgSaveTimer = 0;
const reduceMotion = !!(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);

function bgKey(o){ return [o.type, o.value, o.kind, o.fit, o.blur, o.scrim, o.bubbleA, o.bubbleB, o.headerA, o.composerA, o.edgeBlur, o.snow, o.theme, o.themeColor].join('|'); }
function bgCache(){ try { localStorage.setItem('lansend_bg', JSON.stringify(bg)); } catch(e){} }

// 背景是全局设置：改动推给服务器，别的设备下一次轮询就跟上了
function bgPush(immediate){
  if (bgPushTimer){ clearTimeout(bgPushTimer); bgPushTimer = null; }
  const send = () => {
    bgPushing = true;
    fetch('/api/bg', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(bg)})
      .then(r => r.json())
      .then(j => { bg = Object.assign({}, bg, j); })
      .catch(()=>{})
      .finally(()=>{ bgPushing = false; bgIgnoreUntil = Date.now() + 1200; });
  };
  if (immediate) send(); else bgPushTimer = setTimeout(send, 220);
}

function bgBubbles(){
  const a = Math.max(0, Math.min(100, Number(bg.bubbleA)));
  const b = Math.max(0, Math.min(20, Number(bg.bubbleB) || 0));
  document.body.style.setProperty('--bubble-a', (a / 100).toFixed(2));
  document.body.style.setProperty('--bubble-b', b + 'px');
  document.body.classList.toggle('has-blur', b > 0);
  const ha = Math.max(10, Math.min(100, Number(bg.headerA) || 74));
  const ca = Math.max(10, Math.min(100, Number(bg.composerA) || 78));
  document.body.style.setProperty('--header-a', ha + '%');
  document.body.style.setProperty('--header-bg-a', Math.max(0, ha - 12) + '%');
  document.body.style.setProperty('--composer-a', ca + '%');
  document.body.style.setProperty('--composer-bg-a', Math.max(0, ca - 12) + '%');
  if (window.__snowApply) window.__snowApply(Number(bg.snow) || 0);
}

function bgSave(){ bgCache(); bgBubbles(); bgPush(); }
function extOf(name){ const m = /\.([a-z0-9]+)$/i.exec(name || ''); return m ? m[1].toLowerCase() : ''; }
function bgKindOf(name){ const e = extOf(name); if (BG_VID.indexOf(e) >= 0) return 'video';
  if (BG_IMG.indexOf(e) >= 0) return 'image'; return ''; }
function bgIsPlain(){ return bg.type === 'preset' && bg.value === 'warm'; }

function bgPaint(){
  const blur = Math.max(0, Math.min(24, Number(bg.blur) || 0));
  const filt = blur ? 'blur(' + blur + 'px)' : '';
  if (bgImage) bgImage.style.filter = filt;
  if (bgVideo) bgVideo.style.filter = filt;
  if (bgVeil) bgVeil.style.background = 'rgba(12,11,8,' + (Math.max(0, Math.min(85, Number(bg.scrim) || 0)) / 100) + ')';
  // 两侧压暗到和主列一致：主列透光率 = (1-暗度) × (1-列遮罩)
  const appVeil = parseFloat(getComputedStyle(document.documentElement).getPropertyValue('--app-veil')) || 0.48;
  const sc = bg.type === 'preset' ? 0 : (Math.max(0, Math.min(85, Number(bg.scrim) || 0)) / 100);
  document.documentElement.style.setProperty('--side-veil', (1 - (1 - sc) * (1 - appVeil)).toFixed(3));
  bgSideRender();
}
function bgFit(){
  if (!bgImage && !bgVideo) return;
  // auto：电脑上完整显示（不裁剪），手机上铺满
  let size;
  if (bg.fit === 'cover') size = 'cover';
  else if (bg.fit === 'contain') size = 'contain';
  else size = window.innerWidth > 800 ? 'contain' : 'cover';
  if (bgImage && bg.kind === 'image') bgImage.style.backgroundSize = size;
  if (bgVideo) bgVideo.style.objectFit = size;
}

function bgFail(msg, type){
  bg = Object.assign({}, BG_DEFAULT);
  bgSave(); renderBG();
  toast(msg || '背景已失效，已恢复默认', type || 'err');
}

let bgSideSpec = null;
function bgSideClear(){ bgSideSpec = null; bgSideRender(); }
function bgSideSet(css, isUrl){ bgSideSpec = {css: css, isUrl: isUrl}; bgSideRender(); }
function bgSideRender(){
  bgSide.innerHTML = '';
  const eb = Math.max(0, Math.min(40, Number(bg.edgeBlur) || 0));
  document.documentElement.style.setProperty('--side-blur', eb + 'px');
  if (!eb || !bgSideSpec) return;
  const d = el('div','bgimg');
  if (bgSideSpec.isUrl) d.style.backgroundImage = 'url("' + bgSideSpec.css.replace(/"/g, '%22') + '")';
  else d.style.background = bgSideSpec.css;
  bgSide.appendChild(d);
}

function renderBG(){
  bgBubbles();
  if (bgVideo){ try { bgVideo.pause(); } catch(e){} bgVideo = null; }
  bgImage = null; bgVeil = null;
  bgEl.innerHTML = ''; bgSideClear();
  bgHue = null;
  document.body.classList.toggle('has-bg', !bgIsPlain());
  if (bgIsPlain()) { applyTheme(); return; }

  bgVeil = el('div','bgveil');

  if (bg.type === 'preset'){
    const p = BG_PRESETS.filter(x => x.id === bg.value)[0] || BG_PRESETS[0];
    bgImage = el('div','bgimg');
    bgImage.style.background = p.css;
    // 预设本身就是深色，再压一层遮罩就看不出来了
    bgEl.appendChild(bgImage);
    bgSideSet(p.css, false);
    applyTheme();
    return;
  }

  const url = bg.type === 'item' ? '/v/' + encodeURIComponent(bg.value) : bg.value;
  if (bg.kind === 'video'){
    const v = document.createElement('video');
    v.className = 'bgvid';
    v.muted = true; v.loop = true; v.defaultMuted = true;
    v.setAttribute('muted',''); v.setAttribute('playsinline',''); v.setAttribute('webkit-playsinline','');
    v.preload = 'auto';
    v.addEventListener('error', () => bgFail('视频加载失败，已恢复默认'), {once:true});
    bgEl.appendChild(v); bgEl.appendChild(bgVeil);
    bgVideo = v; v.src = url;
    bgFit(); bgPaint();
    applyTheme();
    extractHue(v, true);
    if (!reduceMotion){ const p = v.play(); if (p && p.catch) p.catch(()=>{}); }
    return;
  }

  bgImage = el('div','bgimg');
  bgImage.style.backgroundImage = 'url("' + url.replace(/"/g, '%22') + '")';
  bgImage.style.backgroundPosition = 'center';
  bgImage.style.backgroundRepeat = 'no-repeat';
  bgImage.style.backgroundColor = '#12110c';
  bgEl.appendChild(bgImage); bgEl.appendChild(bgVeil);
  bgSideSet(url, true);
  bgFit(); bgPaint();
  applyTheme();
  extractHue(url, false);
  const probe = new Image();
  probe.onerror = () => bgFail('背景图已失效，已恢复默认');
  probe.src = url;
}

// 切到别的标签页就别让视频继续跑了
document.addEventListener('visibilitychange', () => {
  if (!bgVideo) return;
  if (document.hidden){ try { bgVideo.pause(); } catch(e){} }
  else if (!reduceMotion){ const p = bgVideo.play(); if (p && p.catch) p.catch(()=>{}); }
});

// 窗口跨过 800px（电脑/手机）或转屏时，重新算一次填充方式
window.addEventListener('resize', () => { if (bg.fit === 'auto') bgFit(); });

function bgSetPreset(id){ bg.type = 'preset'; bg.value = id; bg.kind = 'image'; bgSave(); renderBG(); markBG(); }
function bgSetItem(it){
  const kind = bgKindOf(it.name);
  if (!kind) return;
  bg.type = 'item'; bg.value = it.id; bg.kind = kind;
  bgSave(); renderBG(); markBG();
}
function bgFramePlace(grid, item){
  if (!grid || !grid.offsetParent) return;
  const fr = grid.querySelector('.u015-frame');
  if (!fr) return;
  if (!item){ fr.classList.remove('is-on'); return; }
  fr.style.left = item.offsetLeft + 'px';
  fr.style.top = item.offsetTop + 'px';
  fr.style.width = item.offsetWidth + 'px';
  fr.style.height = item.offsetHeight + 'px';
  fr.classList.add('is-on');
}
function markBG(){
  const sws = bgBody.querySelectorAll('.sw');
  let curSw = null;
  for (let i = 0; i < sws.length; i++){
    const on = bg.type === 'preset' && sws[i].getAttribute('data-id') === bg.value;
    sws[i].setAttribute('aria-checked', String(on));
    if (on) curSw = sws[i];
  }
  const picks = bgBody.querySelectorAll('.pick');
  let curPick = null;
  for (let i = 0; i < picks.length; i++){
    const on = bg.type === 'item' && picks[i].getAttribute('data-id') === bg.value;
    picks[i].setAttribute('aria-checked', String(on));
    if (on) curPick = picks[i];
  }
  bgFramePlace(bgBody.querySelector('.sw-grid'), curSw);
  bgFramePlace(bgBody.querySelector('.pick-grid'), curPick);
}

function bgSlider(label, key, min, max, unit){
  const val = Math.max(min, Math.min(max, Number(bg[key]) || 0));
  const marks = [0, .25, .5, .75, 1].map(p => Math.round(min + (max - min) * p));
  const root = el('div','ux u017 lx-slider');
  root.setAttribute('data-key', key);
  root.setAttribute('data-min', String(min));
  root.setAttribute('data-max', String(max));
  root.setAttribute('data-step', '1');
  root.setAttribute('data-unit', unit || '');
  root.setAttribute('data-value', String(val));
  const head = el('div','u017-head');
  head.appendChild(el('b', null, label));
  head.appendChild(el('span', null, min + '–' + max + (unit || '')));
  root.appendChild(head);
  const track = el('div','u017-track');
  track.innerHTML = '<span class="u017-fill" aria-hidden="true"></span><span class="u017-bub" aria-hidden="true"><span class="u017-val"></span></span><span class="u017-thumb" role="slider" tabindex="0"></span>';
  track.querySelector('.u017-val').textContent = val + (unit || '');
  const th = track.querySelector('.u017-thumb');
  th.setAttribute('aria-label', label);
  th.setAttribute('aria-valuemin', String(min));
  th.setAttribute('aria-valuemax', String(max));
  th.setAttribute('aria-valuenow', String(val));
  th.setAttribute('aria-valuetext', val + (unit || ''));
  root.appendChild(track);
  const ticks = el('div','u017-ticks');
  ticks.setAttribute('aria-hidden', 'true');
  marks.forEach(m => ticks.appendChild(el('span', null, String(m))));
  root.appendChild(ticks);
  return root;
}

window.__onSliderInput = function(key, v){
  if (!(key in bg)) return;
  bg[key] = v;
  bgBubbles(); bgPaint();
  clearTimeout(bgSaveTimer);
  bgSaveTimer = setTimeout(() => { bgSave(); }, 150);
};

let bgClosing = false;
let bgBuilt = false, bgPickGrid = null, bgPickNote = null, bgPickSig = '', bgPickSeq = 0, bgSyncedKey = '';
const bgPosters = new Map(), bgPosterWait = new Map();

function bgPanelKey(){
  return bgKey(bg) + '|' + window.innerWidth + 'x' + window.innerHeight;
}
function bgSyncPanelNow(force){
  const k = bgPanelKey();
  if (!force && k === bgSyncedKey) return;
  if (window.__bgSyncPanel) window.__bgSyncPanel();
  markBG();
  bgSyncedKey = k;
}

// 视频缩略图用离屏 video 取一帧缓存成静态图片，面板里只放 img，重开/拖动时不会重新解码视频
function bgPosterLoad(it, cb){
  const cached = bgPosters.get(it.id);
  if (cached){ cb(cached); return; }
  let arr = bgPosterWait.get(it.id);
  if (arr){ arr.push(cb); return; }
  arr = [cb];
  bgPosterWait.set(it.id, arr);
  const v = document.createElement('video');
  v.muted = true; v.defaultMuted = true; v.setAttribute('muted',''); v.setAttribute('playsinline','');
  v.preload = 'auto';
  v.style.cssText = 'position:fixed;left:-9999px;top:-9999px;width:1px;height:1px;opacity:0;pointer-events:none';
  document.body.appendChild(v);
  let done = false, timer = 0;
  function finish(url){
    if (done) return;
    done = true;
    clearTimeout(timer);
    bgPosterWait.delete(it.id);
    if (url) bgPosters.set(it.id, url);
    try { v.removeAttribute('src'); v.load(); } catch(e){}
    try { v.remove(); } catch(e){}
    arr.forEach(fn => { try { fn(url); } catch(e){} });
  }
  timer = setTimeout(() => finish(''), 5000);
  v.addEventListener('error', () => finish(''), {once:true});
  v.addEventListener('loadeddata', () => {
    try { v.currentTime = Math.min(0.1, (v.duration || 0) / 2 || 0.1); } catch(e){ finish(''); }
  }, {once:true});
  v.addEventListener('seeked', () => {
    try {
      const c = document.createElement('canvas');
      const w = 240, h = 240;
      c.width = w; c.height = h;
      const ctx = c.getContext('2d');
      const sw = v.videoWidth || w, sh = v.videoHeight || h;
      const s = Math.max(w / sw, h / sh);
      const dw = sw * s, dh = sh * s;
      ctx.drawImage(v, (w - dw) / 2, (h - dh) / 2, dw, dh);
      finish(c.toDataURL('image/jpeg', 0.72));
    } catch(e){ finish(''); }
  }, {once:true});
  v.src = '/v/' + encodeURIComponent(it.id) + '#t=0.1';
}

function bgPickMedia(b, it, kind){
  if (kind === 'video'){
    const cached = bgPosters.get(it.id);
    if (cached){
      const im = document.createElement('img');
      im.alt = ''; im.decoding = 'async'; im.src = cached;
      b.appendChild(im);
      b.appendChild(el('span','vd','▶'));
    } else {
      const ph = el('span','pick-ph','▶');
      ph.setAttribute('aria-hidden','true');
      b.appendChild(ph);
    }
    return;
  }
  const im = document.createElement('img');
  im.alt = ''; im.loading = 'lazy'; im.decoding = 'async';
  im.src = '/v/' + encodeURIComponent(it.id);
  b.appendChild(im);
}

function bgPickApplyPoster(id, url){
  const grid = bgPickGrid;
  if (!grid) return;
  const picks = grid.querySelectorAll('.pick');
  for (let i = 0; i < picks.length; i++){
    if (picks[i].getAttribute('data-id') !== id) continue;
    const b = picks[i];
    if (b.querySelector('img')) return;
    const ph = b.querySelector('.pick-ph');
    if (ph) ph.remove();
    const im = document.createElement('img');
    im.alt = ''; im.decoding = 'async'; im.src = url;
    b.insertBefore(im, b.firstChild);
    if (!b.querySelector('.vd')) b.appendChild(el('span','vd','▶'));
    return;
  }
}

// 面板只在第一次打开时构建一次；构建放在升起动画开始之前，缩略图放到动画结束后再加载
function buildBGPanel(){
  if (bgBuilt) return;
  bgBuilt = true;
  bgBody.innerHTML = '';

  bgBody.appendChild(el('div','sect','预设'));
  const grid = el('div','sw-grid');
  grid.appendChild(el('span','u015-frame'));
  BG_PRESETS.forEach(p => {
    const b = el('button','sw');
    b.type = 'button';
    b.setAttribute('role','radio');
    b.setAttribute('aria-checked','false');
    b.setAttribute('aria-label', p.name);
    b.setAttribute('data-id', p.id);
    b.style.background = p.css;
    b.appendChild(el('span', null, p.name));
    const dot = el('i','u015-dot');
    dot.setAttribute('aria-hidden','true');
    dot.innerHTML = '<svg viewBox="0 0 16 16"><path d="M3.5 8.4l3 3 6-6.4"/></svg>';
    b.appendChild(dot);
    b.onclick = () => bgSetPreset(p.id);
    grid.appendChild(b);
  });
  bgBody.appendChild(grid);

  bgBody.appendChild(el('div','sect','从 Drop 里选'));
  const pickGrid = el('div','pick-grid');
  pickGrid.appendChild(el('span','u015-frame'));
  bgBody.appendChild(pickGrid);
  const note = el('div','bgnote','读取中…');
  bgBody.appendChild(note);
  bgPickGrid = pickGrid; bgPickNote = note;

  bgBody.appendChild(el('div','sect','效果'));
  const sliders = [];
  const addSlider = (label, key, min, max, unit) => {
    const r = bgSlider(label, key, min, max, unit);
    bgBody.appendChild(r); sliders.push(r);
  };
  addSlider('模糊', 'blur', 0, 24, '');
  addSlider('暗度', 'scrim', 0, 85, '%');

  // 填充方式：#416 三段标签
  const tabsRoot = el('div','ux u416 lx-tabs');
  tabsRoot.innerHTML = '<div class="u416-tl" role="tablist" aria-label="背景填充方式"><span class="u416-th" aria-hidden="true"></span>' +
    '<button class="u416-tab" type="button" role="tab" aria-selected="false" data-fit="auto">自动</button>' +
    '<button class="u416-tab" type="button" role="tab" aria-selected="false" data-fit="cover">铺满</button>' +
    '<button class="u416-tab" type="button" role="tab" aria-selected="false" data-fit="contain">完整</button></div>';
  bgBody.appendChild(tabsRoot);
  bgBody.appendChild(el('div','bgnote','自动：电脑不裁剪、手机铺满；视频背景模糊更耗电，建议保持 0'));
  const fitTabs = (function (root) {
    const tl = root.querySelector('.u416-tl'), th = root.querySelector('.u416-th');
    const tabs = Array.prototype.slice.call(root.querySelectorAll('.u416-tab'));
    let cur = tabs.findIndex(t => t.getAttribute('data-fit') === bg.fit);
    if (cur < 0) cur = 0;
    function thumb(i, dir) {
      const t = tabs[i], W = tl.clientWidth;
      th.style.setProperty('--tl', dir > 0 ? '.62s' : '.38s');
      th.style.setProperty('--tr', dir > 0 ? '.38s' : '.62s');
      th.style.setProperty('--l', t.offsetLeft + 'px');
      th.style.setProperty('--r', (W - t.offsetLeft - t.offsetWidth) + 'px');
    }
    function paint(focus) {
      tabs.forEach((t, k) => { t.setAttribute('aria-selected', String(k === cur)); t.tabIndex = k === cur ? 0 : -1; });
      thumb(cur, 1);
      if (focus) tabs[cur].focus({ preventScroll: true });
    }
    function select(i, focus) {
      if (i === cur) { if (focus) tabs[i].focus({ preventScroll: true }); return; }
      const d = i > cur ? 1 : -1;
      cur = i;
      thumb(cur, d);
      tabs.forEach((t, k) => { t.setAttribute('aria-selected', String(k === cur)); t.tabIndex = k === cur ? 0 : -1; });
      bg.fit = tabs[cur].getAttribute('data-fit'); bgSave(); bgFit();
      if (focus) tabs[cur].focus({ preventScroll: true });
    }
    tabs.forEach((t, i) => t.addEventListener('click', () => select(i)));
    tl.addEventListener('keydown', e => {
      const n = tabs.length;
      const to = e.key === 'ArrowRight' ? cur + 1 : e.key === 'ArrowLeft' ? cur - 1 : e.key === 'Home' ? 0 : e.key === 'End' ? n - 1 : null;
      if (to === null) return;
      e.preventDefault(); select((to + n) % n, true);
    });
    th.style.transition = 'none';
    paint();
    void th.offsetWidth;
    th.style.transition = '';
    return {
      sync: function () { const i = tabs.findIndex(t => t.getAttribute('data-fit') === bg.fit); if (i < 0) return; cur = i; paint(); },
      relayout: function () { thumb(cur, 1); }
    };
  })(tabsRoot);

  bgBody.appendChild(el('div','sect','气泡'));
  addSlider('不透明', 'bubbleA', 0, 100, '%');
  addSlider('模糊', 'bubbleB', 0, 20, '');
  bgBody.appendChild(el('div','bgnote','调低不透明度会让背景透出来，气泡模糊更吃性能'));

  bgBody.appendChild(el('div','sect','两侧'));
  addSlider('模糊', 'edgeBlur', 0, 40, '');
  bgBody.appendChild(el('div','bgnote','电脑上背景列两侧用同一张图的模糊版，0 就是纯黑'));

  bgBody.appendChild(el('div','sect','顶栏 / 输入框'));
  addSlider('顶栏深浅', 'headerA', 10, 100, '%');
  addSlider('输入框深浅', 'composerA', 10, 100, '%');
  bgBody.appendChild(el('div','bgnote','数值越大底色越深；有背景图时会自动略通透一些'));

  bgBody.appendChild(el('div','sect','下雪'));
  addSlider('雪花', 'snow', 0, 100, '%');
  bgBody.appendChild(el('div','bgnote','0 就是关闭；柔光雪点，减少动态效果模式下不显示'));

  bgBody.appendChild(el('div','sect','主题色'));
  const thRow = el('div','th-grid');
  const pickerHost = el('div');
  let picker = null;
  function syncThemeUI(syncHex) {
    const all = thRow.querySelectorAll('.th');
    for (let i = 0; i < all.length; i++) all[i].classList.toggle('on', all[i].getAttribute('data-id') === bg.theme);
    const cdot = thRow.querySelector('.th[data-id="custom"] .thdot');
    if (cdot) cdot.style.background = bg.themeColor;
    const show = bg.theme === 'custom';
    pickerHost.style.display = show ? '' : 'none';
    if (show && picker && syncHex) picker.setHex(bg.themeColor, true);
  }
  THEME_PRESETS.forEach(t => {
    const b = el('button','th');
    b.type = 'button';
    b.setAttribute('data-id', t.id);
    const dot = el('i','thdot');
    if (t.id === 'auto') dot.style.background = 'linear-gradient(135deg,#d8a24a,#4ea3d8)';
    else if (t.id === 'custom') dot.style.background = bg.themeColor;
    else dot.style.background = rgbHex(hsl2rgb(t.hue, .62, .60));
    b.appendChild(dot);
    b.appendChild(el('span', null, t.name));
    if (bg.theme === t.id) b.classList.add('on');
    b.onclick = () => {
      bg.theme = t.id; bgSave(); applyTheme();
      syncThemeUI(true);
    };
    thRow.appendChild(b);
  });
  bgBody.appendChild(thRow);
  picker = window.__buildPicker(pickerHost, function (rgb, hex) {
    bg.theme = 'custom'; bg.themeColor = hex;
    applyTheme();
    clearTimeout(bgSaveTimer);
    bgSaveTimer = setTimeout(() => { bgSave(); }, 150);
    syncThemeUI(false);
  });
  bgBody.appendChild(pickerHost);
  window.__picker = picker;
  syncThemeUI(true);

  bgBody.appendChild(el('div','sect','图片或视频地址'));
  const urlRow = el('div','bgrow');
  const urlInp = document.createElement('input');
  urlInp.type = 'text'; urlInp.placeholder = 'http://192.168.1.10/xxx.mp4';
  const urlBtn = el('button','bgbtn','应用');
  urlBtn.onclick = () => {
    const v = urlInp.value.trim();
    if (!v) return;
    bg.type = 'url'; bg.value = v; bg.kind = bgKindOf(v) || 'image';
    bgSave(); renderBG(); markBG(); toast('已应用');
  };
  urlRow.appendChild(urlInp); urlRow.appendChild(urlBtn);
  bgBody.appendChild(urlRow);

  bgBody.appendChild(el('div','sect',''));
  const actRow = el('div','bgrow');
  const upBtn = el('button','bgbtn','上传图片/视频');
  upBtn.onclick = () => bgFileInput.click();
  const resetBtn = el('button','bgbtn','恢复默认');
  resetBtn.onclick = () => { bgFail('已恢复默认背景', 'ok'); openBG(); };
  actRow.appendChild(upBtn); actRow.appendChild(resetBtn);
  bgBody.appendChild(actRow);

  window.__initSliders(bgBody);
  window.__bgFitTabs = fitTabs;
  window.__bgSyncPanel = function () {
    sliders.forEach(r => {
      const k = r.getAttribute('data-key');
      if (window.__sliders && window.__sliders[k]) window.__sliders[k].set(Number(bg[k]) || 0);
    });
    fitTabs.sync();
    syncThemeUI(true);
  };
  bgSyncPanelNow(true);
}

// 已投递的图片和视频，最新的排前面；列表没变就复用已有缩略图
async function bgLoadPicks(){
  if (!bgBuilt) return;
  const seq = ++bgPickSeq;
  let j;
  try {
    const r = await fetch('/api/items', {cache:'no-store'});
    j = await r.json();
  } catch(e){
    if (seq === bgPickSeq && !bgPickSig) bgPickNote.textContent = '读取失败，稍后再试';
    return;
  }
  if (seq !== bgPickSeq) return;
  const list = (j.items || []).filter(it => it.kind === 'file' && bgKindOf(it.name)).reverse();
  const sig = list.map(it => it.id).join(',');
  bgPickNote.textContent = list.length ? ('共 ' + list.length + ' 个 · 剩余空间 ' + j.free) : '还没有图片或视频，上面传一个就会出现在这里';
  if (sig === bgPickSig){ markBG(); return; }
  bgPickSig = sig;
  const pickGrid = bgPickGrid;
  pickGrid.innerHTML = '';
  pickGrid.appendChild(el('span','u015-frame'));
  list.forEach(it => {
    const kind = bgKindOf(it.name);
    const b = el('button','pick');
    b.type = 'button';
    b.setAttribute('role','radio');
    b.setAttribute('aria-checked','false');
    b.setAttribute('data-id', it.id);
    b.title = it.name;
    bgPickMedia(b, it, kind);
    if (kind === 'video' && !bgPosters.has(it.id)){
      bgPosterLoad(it, url => { if (url) bgPickApplyPoster(it.id, url); });
    }
    const dot = el('i','u015-dot');
    dot.setAttribute('aria-hidden','true');
    dot.innerHTML = '<svg viewBox="0 0 16 16"><path d="M3.5 8.4l3 3 6-6.4"/></svg>';
    b.appendChild(dot);
    b.onclick = () => { bgSetItem(it); toast('已设为背景'); };
    pickGrid.appendChild(b);
  });
  markBG();
}

function openBG(){
  // 已经打开时（上传完成、恢复默认）只刷新内容，不重播升起动画
  if (bgPanel.classList.contains('on') && !bgClosing){
    if (bgPickGrid) bgPickGrid.classList.remove('is-wait');
    bgSyncPanelNow(false);
    bgLoadPicks();
    return;
  }
  const wasOn = bgPanel.classList.contains('on');
  bgClosing = false;
  bgPanel.classList.add('on');
  bgPanel.setAttribute('aria-hidden','false');
  if (bgBtn) bgBtn.setAttribute('aria-expanded','true');
  // 面板构建放在升起动画开始之前，缩略图等动画结束后再加载，避免动画期间重建 DOM / 解码图片造成卡顿
  buildBGPanel();
  bgBody.scrollTop = 0;
  bgSyncPanelNow(false);
  // 重开时缓存里已有缩略图，动画期间先隐藏媒体，只留深色占位块，避免升起时重新栅格化/解码
  if (bgPickGrid) bgPickGrid.classList.add('is-wait');
  const afterOpen = () => {
    if (!bgPanel.classList.contains('on') || bgClosing) return;
    if (bgPickGrid) bgPickGrid.classList.remove('is-wait');
    bgLoadPicks();
  };
  if (window.__bgSheet){
    if (wasOn || reduceMotion){
      window.__bgSheet.open(afterOpen);
    } else {
      window.__bgSheet.prepare();
      requestAnimationFrame(() => requestAnimationFrame(() => {
        if (bgPanel.classList.contains('on') && !bgClosing) window.__bgSheet.open(afterOpen);
      }));
    }
  }
}

function closeBG(){
  if (!bgPanel.classList.contains('on') || bgClosing) return;
  bgClosing = true;
  if (bgBtn) bgBtn.setAttribute('aria-expanded','false');
  const finish = () => {
    bgPanel.classList.remove('on');
    bgPanel.setAttribute('aria-hidden','true');
    if (bgPickGrid) bgPickGrid.classList.remove('is-wait');
    bgClosing = false;
    if (bgBtn) bgBtn.focus({ preventScroll: true });
  };
  if (window.__bgSheet) window.__bgSheet.close(finish); else finish();
}
window.addEventListener('resize', () => {
  if (!bgPanel.classList.contains('on')) return;
  if (window.__bgFitTabs) window.__bgFitTabs.relayout();
  markBG();
});
bgBtn.onclick = openBG;
bgClose.onclick = closeBG;
bgPanel.onclick = e => { if (e.target === bgPanel) closeBG(); };
document.addEventListener('keydown', e => { if (e.key === 'Escape') closeBG(); });

const bgFileInput = document.createElement('input');
bgFileInput.type = 'file'; bgFileInput.accept = 'image/*,video/*'; bgFileInput.hidden = true;
document.body.appendChild(bgFileInput);
bgFileInput.onchange = async () => {
  const f = bgFileInput.files && bgFileInput.files[0];
  if (!f) return;
  const kind = bgKindOf(f.name);
  if (!kind){ toast('这个格式不支持做背景', 'err'); bgFileInput.value = ''; return; }
  if (f.size > 50 * 1024 * 1024) toast('文件较大，会占用网盘内存');
  const fd = new FormData();
  fd.append('files', f);
  fd.append('uid', UID);
  toast('上传中…');
  try {
    await fetch('/upload', {method:'POST', body:fd});
    const r = await fetch('/api/items', {cache:'no-store'});
    const j = await r.json();
    const list = (j.items || []).filter(it => it.kind === 'file' && bgKindOf(it.name));
    const newest = list[list.length - 1];
    if (newest){ bgSetItem(newest); toast('已设为背景'); }
  } catch(e){ toast('上传失败', 'err'); }
  bgFileInput.value = '';
  refresh(true);
  openBG();
};

// 服务器上的设置才是准的；本地缓存只用来让页面第一帧就画对
function bgAdopt(s){
  if (!s || bgPushing || Date.now() < bgIgnoreUntil) return;
  if (bgKey(s) === bgKey(bg)) return;
  bg = Object.assign({}, bg, s);
  bgCache(); renderBG(); markBG();
  if (bgPanel.classList.contains('on') && window.__bgSyncPanel) window.__bgSyncPanel();
}

// ---------- 主题色 ----------
let bgHue = null;
const THEME_PRESETS = [
  {id:'auto',   name:'跟随', hue:null},
  {id:'amber',  name:'琥珀', hue:38},
  {id:'sky',    name:'天蓝', hue:205},
  {id:'moss',   name:'苔绿', hue:132},
  {id:'violet', name:'紫',   hue:266},
  {id:'rose',   name:'粉',   hue:335},
  {id:'custom', name:'自选', hue:null}
];
const PRESET_HUE = {warm:38, graphite:210, indigo:228, moss:132, clay:20, black:null};

function hsl2rgb(h, s, l){
  h = ((h % 360) + 360) % 360;
  s = Math.max(0, Math.min(1, s)); l = Math.max(0, Math.min(1, l));
  const c = (1 - Math.abs(2*l - 1)) * s;
  const x = c * (1 - Math.abs((h/60) % 2 - 1));
  const m = l - c/2;
  let r = 0, g = 0, b = 0;
  if (h < 60) { r = c; g = x; }
  else if (h < 120) { r = x; g = c; }
  else if (h < 180) { g = c; b = x; }
  else if (h < 240) { g = x; b = c; }
  else if (h < 300) { r = x; b = c; }
  else { r = c; b = x; }
  return [Math.round((r+m)*255), Math.round((g+m)*255), Math.round((b+m)*255)];
}
function rgb2hsl(r, g, b){
  r /= 255; g /= 255; b /= 255;
  const max = Math.max(r, g, b), min = Math.min(r, g, b), l = (max + min) / 2;
  if (max === min) return [0, 0, l];
  const d = max - min;
  const s = l > .5 ? d / (2 - max - min) : d / (max + min);
  let h;
  if (max === r) h = (g - b) / d + (g < b ? 6 : 0);
  else if (max === g) h = (b - r) / d + 2;
  else h = (r - g) / d + 4;
  return [h * 60, s, l];
}
function rgbHex(c){ return '#' + c.map(v => ('0' + Math.max(0, Math.min(255, v)).toString(16)).slice(-2)).join(''); }
function hex2rgb(s){
  const m = /^#?([0-9a-f]{6})$/i.exec(s || '');
  if (!m) return [216, 162, 74];
  const n = parseInt(m[1], 16);
  return [(n >> 16) & 255, (n >> 8) & 255, n & 255];
}
function relLum(c){
  const f = v => { v /= 255; return v <= .03928 ? v / 12.92 : Math.pow((v + .055) / 1.055, 2.4); };
  return .2126 * f(c[0]) + .7152 * f(c[1]) + .0722 * f(c[2]);
}

// 从背景图里挑一个最"有存在感"的色相：按饱和度加权，太黑太白的不算
function hueOfPixels(d){
  const bins = new Array(24).fill(0);
  let total = 0;
  for (let i = 0; i < d.length; i += 4){
    if (d[i+3] < 128) continue;
    const h = rgb2hsl(d[i], d[i+1], d[i+2]);
    if (h[2] < 0.08 || h[2] > 0.92) continue;
    const w = h[1] * (1 - Math.abs(h[2] - 0.5) * 1.2);
    if (w <= 0) continue;
    bins[Math.floor((h[0] % 360) / 15) % 24] += w;
    total += w;
  }
  if (total < 0.5) return null;
  let bi = 0;
  for (let i = 1; i < 24; i++) if (bins[i] > bins[bi]) bi = i;
  return bi * 15 + 7.5;
}

function extractHue(src, isVideo){
  const finish = hue => {
    bgHue = hue;
    if (bg.theme === 'auto' || !bg.theme) applyTheme();
  };
  const read = node => {
    try {
      const c = document.createElement('canvas');
      c.width = 48; c.height = 48;
      const g = c.getContext('2d');
      g.drawImage(node, 0, 0, 48, 48);
      finish(hueOfPixels(g.getImageData(0, 0, 48, 48).data));
    } catch(e){ finish(null); }
  };
  if (isVideo){
    if (src.readyState >= 2) read(src);
    else src.addEventListener('loadeddata', () => read(src), {once:true});
    return;
  }
  const img = new Image();
  img.onload = () => read(img);
  img.onerror = () => finish(null);
  img.src = src;
}

function themeHue(){
  if (bg.theme === 'custom') return rgb2hsl.apply(null, hex2rgb(bg.themeColor))[0];
  if (bg.theme && bg.theme !== 'auto'){
    const p = THEME_PRESETS.filter(x => x.id === bg.theme)[0];
    return p ? p.hue : null;
  }
  if (bgHue !== null) return bgHue;
  if (bg.type === 'preset' && bg.value in PRESET_HUE) return PRESET_HUE[bg.value];
  return null;
}

function applyTheme(){
  const root = document.documentElement.style;
  const hue = themeHue();
  if (hue === null || isNaN(hue)){
    root.setProperty('--accent', '#d8a24a');
    root.setProperty('--accent-ink', '#1a1710');
    root.setProperty('--surface', '#15140f');
    root.setProperty('--surface-2', '#191811');
    root.setProperty('--panel', '#1b1a14');
    root.setProperty('--line', '#26241c');
    root.setProperty('--bubble', '38,36,28');
    root.setProperty('--bubble-me', '49,44,28');
    root.setProperty('--bubble-border', '#35322a');
    root.setProperty('--bubble-me-border', '#514527');
    return;
  }
  const accent = (bg.theme === 'custom') ? rgbHex(hex2rgb(bg.themeColor)) : rgbHex(hsl2rgb(hue, .62, .60));
  root.setProperty('--accent', accent);
  root.setProperty('--accent-ink', relLum(hex2rgb(accent)) > 0.35 ? '#14120d' : '#f6f0e4');
  root.setProperty('--surface', rgbHex(hsl2rgb(hue, .10, .075)));
  root.setProperty('--surface-2', rgbHex(hsl2rgb(hue, .11, .095)));
  root.setProperty('--panel', rgbHex(hsl2rgb(hue, .11, .105)));
  root.setProperty('--line', rgbHex(hsl2rgb(hue, .10, .17)));
  root.setProperty('--bubble', hsl2rgb(hue, .09, .16).join(','));
  root.setProperty('--bubble-me', hsl2rgb(hue, .13, .20).join(','));
  root.setProperty('--bubble-border', rgbHex(hsl2rgb(hue, .10, .25)));
  root.setProperty('--bubble-me-border', rgbHex(hsl2rgb(hue, .16, .31)));
  const meta = document.querySelector('meta[name=theme-color]');
  if (meta) meta.setAttribute('content', rgbHex(hsl2rgb(hue, .12, .08)));
}

renderBG();
window.__bgReady = true;
fetch('/api/bg', {cache:'no-store'}).then(r => r.json()).then(bgAdopt).catch(()=>{});

// 手机弹出输入法时，可用高度会变矮。优先信任「布局视口高度」——
// Edge/Chrome 在 interactive-widget=resizes-content 下会精确地把它缩到键盘上方，
// 而 visualViewport.height 在这类浏览器里会多减掉底部工具栏，导致底部留一条空白。
const appEl = document.getElementById('app');
const baseH = window.innerHeight;   // 打开页面时（键盘没弹）的高度，作为基准
let lastH = 0;
function visibleHeight(){
  const ih = window.innerHeight;
  const vv = window.visualViewport;
  if (!vv) return ih;
  if (ih <= baseH - 40) return Math.max(ih, Math.round(vv.height)); // 视图已被键盘缩小
  if (vv.height < ih - 40) return Math.round(vv.height);            // 老内核只缩可视区
  return ih;
}
function fitViewport(){
  const h = visibleHeight();
  if (!h || h === lastH) return;
  lastH = h;
  appEl.style.height = h + 'px';
  const vv = window.visualViewport;
  if (vv && vv.offsetTop) window.scrollTo(0, vv.offsetTop);
  if (stickBottom) feed.scrollTop = feed.scrollHeight;
}

// 键盘动画过程中高度会来回跳几个值，多采样几次，保证最后落在稳定值上
function settle(){
  [0,60,140,260,420,650,900,1300].forEach(ms => setTimeout(fitViewport, ms));
}
let pollTimer = null;
function startPoll(){
  stopPoll();
  pollTimer = setInterval(fitViewport, 250);
}
function stopPoll(){ if (pollTimer){ clearInterval(pollTimer); pollTimer = null; } }

if (window.visualViewport){
  visualViewport.addEventListener('resize', settle);
  visualViewport.addEventListener('scroll', fitViewport);
}
window.addEventListener('resize', settle);
window.addEventListener('orientationchange', ()=> setTimeout(settle, 200));
txt.addEventListener('focus', ()=>{ settle(); startPoll(); });
txt.addEventListener('blur',  ()=>{ stopPoll(); settle(); });
settle();
</script>
</body></html>`

const ledPageHTML = `<!DOCTYPE html>
<html lang="zh-CN"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1,maximum-scale=1,interactive-widget=resizes-content">
<meta name="theme-color" content="#15140f">
<link rel="icon" type="image/png" href="data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAEAAAABACAYAAACqaXHeAAAAAXNSR0IArs4c6QAAAARnQU1BAACxjwv8YQUAAAAJcEhZcwAADsMAAA7DAcdvqGQAAAqJSURBVHhe3dtpcBPnGQdwf+y0KNZpaXclrWRL8gU+MLbxhYGCTaEhXCmBTEFQQsxlDDRQSAuElhAgjUPSQJwAJpnpQDs0bgMUjB1sjgSKIQSacKQw9CCYy5a57Jl+6NN53vXK0rva1UpmBss7858BBrB///fYXWs3Lk7lwfMmi5s3eZMcxm0uh6mpOyAmSQxvJEmUidOuHIfNoBjeqpfEbtU3CdHV2lhdBW+Od9Dff9RHEm8a43aamtzOHqyYdA8DGSksDBKTzJAMlItHOekei2LS3GZJkpPMWIAQToiN04OV012ysXov7VF9uHlTlgjHIHZoNg+jitwwdngKyQ8L3TBiaJKqDA+X/OgyssAV9P3kZ/GkFCyhO+c4zjCc9ikeHj5hgttp7BLgFijNTyL/eV6mHdLclj4x7bunftDIu5wmyEq3kkLxe/YkCkVYWR2wrK6CdoY8cJ2Loz4kw0pGPDOVlUz/voYPGHGSVJcZRhS4IGeQlRRAwmi30d6gQxh5E3gSTVCU4ySh4bGAF4NoLKB4iBNsnFACx+h+QbvJIax5YdrjPxiSYZfAYw0vJs3D9JTAYOIn0P44l9N4DvG5mXYoHOyQwGMVLwaXMW6QWADLaFt5nv+eHy9OfTxV4WZHw2MdL6x/HZkFuIlzjBY4Jr7KX4DbaTyJBeDOGYsbnho8Jok3kI3RymiBtWhbCT6ZNzsQjxc0eL7ur3hh1LXkWgYv1jiLFjhz/PA4F2+sQiiue3rj6294RON1DVrx16xFWx3ncph2I7as2AMpLnO/xmNw+pcPSxaXwUksgNzU4KVkf8eLwYs7p80AbIL2epzLYbyOI48zIJbxBYMdqvCY0rxE8DgTgDVrAWcAOf3hTUWs4RN5AyycngfX6lfCgul5qvAhCxDPALGCx+v8FbML4NqBSnh04R24d2QR5GZYVeERLSkA7+VJAX0cj/D1i4bB9f1z4X7LOnh8aTvcO7oELuyZqRovKQBHPbAAGt0X8FlpLGxZPgpaD8+HtqbFZNQ7r9RC2/HlcPez+bBzzRjV+NAFJDOkABr9tPH5WXaoXTcO2poWQVvTQvB9vpKMeue3u6D981cJ/m7jPJg3NVs1PrAAhhTAGxULoLF0aCwdGq0GP7rQBXvfnARtzQgX8A/ObiRwTMfpdX78ncZ5kDuIk6Dl8CELwLNAqAJoLB0aS4dGh8NPGpUK+96ZAm3NlX58+/Gl8OjrrX78g7ObgvBf7f6pBK2ExwwTC0iIhziEhiqAxtKhsXRotBJ+xnOZ0LzjRWgn8B58x6k10Hl5px//8PyWIPydhgrYvrpcAlfC46iTAhwm+QJoLB0aS4dGy+EXTMuFL3fPgvaji4Pw7c1V8PCr30Lntx/58TgL7h5ZGIS/3VABi6fnRIQPLMASqgAaS4fG0qHRNB5Pu8tmFsDXe+cIcApPNrqLNUF4/P29pioJ/vbhl2FknnBjoxaPo44FuEMVQGPp0Fg6NDoQj3dha+eVwtV9FdB+tCok/sGZ16HrSm0w/vIOaDu2LCT+6p9nR4yXLQB/lEyDnwQ+O52DDVUj4d+HFoDvGMKl+PZjS+HRhXehi8B78Lj+20+sCInH7NkwLmI8oqUFeJQLoLF0aDSmIMsO764aA7ePVILv2BJZfMepX0Ln5R1S/JVd4Du1WhZ/u34uvDIjL2K8pAAEKhVAY+nQ8OH5Tvh4/XjwHV8KvuMIl8EfrYIHX24k8FD4jpb1ivhb9XPJ+qfR4fARFUBj6QTCy4rdUPf289BB4Mp434kV8PibrbL4B+c2h8VfrfNK0GrwgQWYTQoF0Fg6InxyWRo0fvAidJxYpgp///Rr0HllpyxeONcvUMTfqn8J9rw+VgJXgxcLwLORbAE0lg7CvROz4G+/nyXAVeB9R5fAw/NvQdc/BHgoPJ7r7322MCz+1qGX4JUZuVHhSQG5CgXQWDpkg8vmychjfj6rkOzymD9VT4GGmunQUDMNbjVW+vEdX6yCxxc/UMQ/vvQh3GuuUoW/dWgOlBcmRoVHtGwBNJYOveGJoa/w6Lu6i3+YqYjH0x2e69Xi//XpbHBY9VHh5QvIVy6ARqvF56QzUL8+F07XjIOHf98mxV/ZBe0nVqrGtx6cA/urx0eND1kAXqUpFUCj1eIx5UVOUgDm+JYR0HYGr/F78L5TayPCtx78Gbz2cmHUeEkBCFQqgEZHgsfMn5zuLwDTuLEAbhxZRfD3WzZEjMc8W+qOGh9RATQ6Ujz+AHOVNzuoADHf/HFOVPh//sVLvodo8YEFJBifkS+ARkeDx7y1ME+CP/hGCXicBnIvHwn+5l9nw77q8b3CiwXgD4JkC6DR0eIxtSsLg/ANG4sJXvwZ3vZflanGY9bMLegVPmwBNLo3eMzedcU9+E3FkJ3a/fl8wG0s3tWpwd88MAt+XJLUKzyiZQug0b3FYz5dX9K9+RVCUTYnwWOcNj3UvTk+LP67A7PA7TBK0JHgIy6gN3hM/cYSgh9dwIfEi8ELm082PauIb9o6UYKOFB+yAHziMlQBvcXjpzW45qeVuRXx4kUNlnD4dxND4r/b74XNi0sk8EjxkgIQGqqAJ4HHhBt5+obG4zRB8/uTJfgb+70wtTzFj/aOc8MX742Cyx+PhTM1ZbDamwE2RhcWr6qAJ4WP5OOqwOAjO83bJgXhb+ybCa7u9T/3uWQCp/ObOdlh8YEFmAwaaQFPGy9e4eFm1/LRT/z4I+9N8I/+2ZoyAv7PoUp4fG0vtDa96i/BZTco4v0F2EMU0Ffw4nl+cBoDLbueJwVsriwm+LyBjB/735uNAB1n4H/tp/x/Vl5gl4DplOQ6FQroI3hxtAenMtBSOwWmlieT3+M6v7BzDMHeObmBFOA7v81fQIZbuMSVC6KDCrBzulb8hHh0sbvP4cVkpzJk/Ytr++1FQyTrH7NnTbEETOMlBdisupO8TQ8/Kk3pk3gxgZsbrvPty4cG4T/5dYni6It4DD4saWd1YNRrWnEG1CEcHx1z2IwSeF/DByY3nSFrviiDkYDl8JiykmTy9Qx6zbk4G6dbiwXgU1YZqWzM4MXQWDo0Hqc+LgGjQQNGw4DaOJ7TD0XowBQWinIc/RqPyRlog/RkRihA94MXyPPCVlbXimcAXBv42kl/xePXQyN+fYNO0xUfH68lBdg4fRWisZniIYlSdD/AB42+XgMG3YBq/+Py+PIAzgIsAZcB/qX+hsebPlz7JsMzZPRNpu9b/AWQWcDqvQjF10pK8xPBk5jQb/AsIzwVwiRou0dfszYILx5WVleNYCdvJCXguzaxjseRRzxrEfB6naaOdgcdHKs9iCXwVgN5xQTfFcQLpVjD49fDt19w2osjr9drzvk3PqUD368TRz4zjYOR3S9N4m1qX8fznIE8lYK7PRaAa14ceVV48WAtugrWovXhyNtZPWSmcuSGCR+rxwcNlYJTTlVyexcc3cDg/Qx+xokPf2P53eu9S3bNhzt4Pl7LWrQbWLO2SxxxvHtMTkwgDxoqxmEiwQcRQkV8OUMu4oPbsrFLgzNPuMLTELxRN6BWsttHc+BpkjXrXuAs2lrOrL1ET/enPe3FGA0Drhv0mt0mvcarFv5/jL29A9PSJqUAAAAASUVORK5CYII=">
<title>灯带 · Drop</title>
<style>
:root{--accent:#d8a24a;--accent-ink:#1a1710;--surface:#15140f;--surface-2:#191811;--panel:#1b1a14;--line:#26241c;--text:#eee7d7;--muted:#8d8674}
*{box-sizing:border-box;-webkit-tap-highlight-color:transparent}
html,body{height:100%;margin:0}
body{background:#0e0d0a;color:var(--text);font:15px/1.55 -apple-system,"PingFang SC","Microsoft YaHei",sans-serif;display:flex;justify-content:center}
#app{width:100%;max-width:760px;height:100vh;height:100dvh;display:flex;flex-direction:column;background:var(--surface);border-left:1px solid var(--line);border-right:1px solid var(--line);overflow:hidden}
@media (max-width:760px){#app{border-left:0;border-right:0}}
header{padding:12px calc(28px + var(--sbw, 0px)) 10px 28px;border-bottom:1px solid #2a2820;display:flex;align-items:center;gap:10px;flex:none}
header b{font-size:16px;font-weight:600}
#back{color:var(--accent);text-decoration:none;font-size:13px;background:var(--surface-2);border:1px solid #3b382d;border-radius:8px;padding:4px 10px;flex:none}
#stat{color:var(--muted);font-size:12px;min-width:0;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
main{flex:1;overflow-y:auto;padding:12px 13px 24px;scrollbar-width:thin;scrollbar-color:#3a3528 transparent}
main.off .card{display:none}
.card{background:var(--panel);border:1px solid #2e2b22;border-radius:14px;padding:12px 14px;margin-bottom:12px}
.ch{display:flex;align-items:center;gap:8px;margin-bottom:10px}
.ch b{font-size:14px;font-weight:600}
.hint{color:var(--muted);font-size:11px}
.ch .mini{margin-left:auto}
.mini{background:#2e2b22;border:1px solid #3b382d;color:#cfc7b4;border-radius:8px;padding:4px 10px;font-size:12px;cursor:pointer;font-family:inherit}
.mini:active{background:#3a362b}
.mini:disabled{opacity:.55;cursor:default}
.strips{display:grid;grid-template-columns:repeat(3,1fr);gap:8px}
.strip{position:relative;background:#232118;border:1.5px solid #35322a;border-radius:12px;padding:9px 9px 8px;cursor:pointer;user-select:none;min-width:0}
.strip.on{border-color:var(--accent);box-shadow:0 0 0 1px var(--accent) inset}
.strip .nm{font-size:13px;font-weight:600;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;padding-right:20px}
.strip .pr{display:inline-block;margin-top:4px;font-size:10px;border-radius:6px;padding:1px 5px;background:#2b2820;color:#b3a98f}
.strip .pr.mr{color:#ffcf7a}
.strip .pr.elk{color:#8fe3ff}
.strip .st{display:flex;align-items:center;gap:5px;font-size:11px;color:var(--muted);margin-top:6px}
.dot{width:7px;height:7px;border-radius:50%;background:#5a5546;flex:none}
.dot.ok{background:#4ade80;box-shadow:0 0 6px rgba(74,222,128,.7)}
.strip .sw{width:100%;height:6px;border-radius:3px;margin-top:7px;background:#333}
.strip .ef{font-size:10px;color:#9c9584;margin-top:4px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis}
.mono{font-family:ui-monospace,Consolas,monospace;color:var(--accent);font-size:12px;margin-left:auto}
.presets{display:flex;flex-wrap:wrap;gap:8px;justify-content:center;margin-bottom:10px}
.pre{position:relative;width:26px;height:26px;padding:0;border:0;border-radius:50%;background:var(--u479-s);box-shadow:inset 0 0 0 1px rgba(0,0,0,.1);cursor:pointer;transition:transform .4s cubic-bezier(.34,1.8,.5,1)}
.pre:hover{transform:scale(1.15)}
.pre:active{transform:scale(.9);transition-duration:.1s}
.pre::after{content:"";position:absolute;inset:-3.5px;border-radius:50%;box-shadow:0 0 0 1.5px var(--u479-s);opacity:0;transform:scale(.7);transition:opacity .2s,transform .4s cubic-bezier(.34,1.8,.5,1)}
.pre[aria-pressed="true"]::after{opacity:1;transform:none}
.pre:focus-visible{outline:2px solid var(--ux-accent);outline-offset:5px}
.row{display:flex;align-items:center;gap:10px;margin:8px 0}
.row label{font-size:12px;color:#9c9584;width:40px;flex:none}
.row input[type=range]{flex:1;accent-color:var(--accent);height:2px}
.row output{font-size:12px;color:#cfc7b4;width:42px;text-align:right;font-variant-numeric:tabular-nums}
.btns{justify-content:center;gap:10px;margin-top:10px}
.btn{background:#2e2b22;border:1px solid #3b382d;color:#cfc7b4;border-radius:10px;padding:8px 18px;font-size:13px;cursor:pointer;font-family:inherit}
.btn:active{background:#3a362b}
.efProto{margin-top:6px}
.efProto+.efProto{margin-top:14px;padding-top:12px;border-top:1px solid #2a2720}
.efProto.dim{opacity:.42}
.eh{display:flex;align-items:center;gap:8px;margin-bottom:8px}
.badge{font-size:11px;border-radius:6px;padding:2px 7px;font-weight:600}
.badge.mr{background:#3a2f1a;color:#ffcf7a}
.badge.elk{background:#16303a;color:#8fe3ff}
.efGrid{display:grid;grid-template-columns:repeat(auto-fill,minmax(92px,1fr));gap:6px;max-height:260px;overflow-y:auto;padding-right:2px;scrollbar-width:thin;scrollbar-color:#3a3528 transparent}

/* ---------- Lucian UX/UI Prompt tokens：Drop 只有深色主题，直接映射到现有配色 ---------- */
/* Lucian UX/UI Prompt tokens · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/ */
:root{
  --ux-page:#0e0d0a;--ux-surface:var(--surface);--ux-surface-2:var(--surface-2);--ux-surface-3:#232118;
  --ux-ink:#eee7d7;--ux-ink-2:#b3a98f;--ux-ink-3:#8d8674;
  --ux-line:rgba(238,231,215,.09);--ux-line-2:#35322a;
  --ux-accent:var(--accent);--ux-accent-2:#4ea3d8;--ux-accent-soft:rgba(216,162,74,.14);--ux-accent-ink:var(--accent-ink);
  --ux-mint:#4ade80;--ux-warn:#ff9a4d;--ux-danger:#c9663f;
  --ux-glass:rgba(21,20,15,.72);--ux-glass-line:rgba(238,231,215,.12);
  --ux-shadow:rgba(0,0,0,.35);--ux-shadow-strong:rgba(0,0,0,.6);
  --ux-grad:linear-gradient(120deg,var(--accent),color-mix(in srgb,var(--accent) 65%,#fff));
  --ux-ease:cubic-bezier(.2,.8,.2,1);--ux-spring:cubic-bezier(.34,1.45,.64,1);
}
.ux,.ux *,.ux *::before,.ux *::after{box-sizing:border-box}
.ux{font-family:inherit;color:var(--ux-ink);-webkit-font-smoothing:antialiased;letter-spacing:-.01em;-webkit-tap-highlight-color:transparent;word-break:keep-all;overflow-wrap:break-word}
:where(.ux) :is(button,input,textarea,select){font:inherit;color:inherit}
:where(.ux) button{cursor:pointer}
.ux :focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.ux [hidden]{display:none!important}
@media (prefers-reduced-motion:reduce){.ux,.ux *,.ux *::before,.ux *::after{animation-duration:.001ms!important;animation-iteration-count:1!important;transition-duration:.001ms!important;scroll-behavior:auto!important}}

/* Lucian #013 Stretchy switch · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#013 */
.u013{--on:linear-gradient(135deg,#ffcf7a,#d8a24a 55%,#c98a2e);position:relative;width:100%;max-width:300px;height:auto;margin:2px auto 0;padding:4px 0 2px;display:flex;flex-direction:column;align-items:center;justify-content:center;gap:12px}
.u013-sw{position:relative;width:140px;height:76px;border:0;padding:0;border-radius:999px;background:var(--ux-surface-3);touch-action:none;box-shadow:inset 0 2px 6px rgba(0,0,0,.12),inset 0 0 0 1px var(--ux-line);transition:box-shadow .5s var(--ux-ease)}
.u013-sw::before{content:"";position:absolute;inset:0;border-radius:inherit;background:var(--on);opacity:0;transition:opacity .45s var(--ux-ease)}
.u013-sw:focus-visible{outline:2px solid var(--ux-accent);outline-offset:4px}
.u013.is-on .u013-sw::before{opacity:1}
.u013.is-on .u013-sw{box-shadow:inset 0 2px 6px rgba(0,0,0,.12),0 16px 30px -16px rgba(216,162,74,.8)}
.u013-knob{position:absolute;top:8px;left:8px;width:60px;height:60px;border-radius:999px;background:#fff;display:grid;place-items:center;box-shadow:0 1px 0 rgba(255,255,255,.9) inset,0 6px 14px -4px rgba(0,0,0,.28),0 0 0 .5px rgba(0,0,0,.06);transition:left .5s var(--ux-spring),width .32s var(--ux-ease)}
.u013.is-on .u013-knob{left:72px}
.u013.is-stretch .u013-knob{width:84px;transition:left .5s var(--ux-spring),width .18s var(--ux-ease)}
.u013.is-on.is-stretch .u013-knob{left:48px}
.u013.is-drag .u013-knob{transition:width .2s var(--ux-ease)}
.u013-knob svg{width:24px;height:24px;fill:none;stroke-width:3;stroke-linecap:round;stroke-linejoin:round}
.u013-x{stroke:#A3A0AA;stroke-dasharray:14;stroke-dashoffset:0;transition:stroke-dashoffset .3s var(--ux-ease) .1s}
.u013-v{stroke:var(--ux-accent);stroke-dasharray:20;stroke-dashoffset:20;transition:stroke-dashoffset .35s var(--ux-ease)}
.u013.is-on .u013-x{stroke-dashoffset:14;transition-delay:0s}
.u013.is-on .u013-v{stroke-dashoffset:0;transition-delay:.18s}
.u013-txt{width:100%;max-width:260px;text-align:center}
.u013-txt b{display:block;font-size:18px;font-weight:740;letter-spacing:-.03em}
.u013-sub{position:relative;display:block;height:20px;margin-top:5px;overflow:hidden;font-size:14px;color:var(--ux-ink-3)}
.u013-sub span{display:block;line-height:20px;transition:transform .5s var(--ux-spring),opacity .3s var(--ux-ease)}
.u013-sub span+span{position:absolute;left:0;right:0;top:0;transform:translateY(100%);opacity:0;color:var(--ux-mint);font-weight:620}
.u013.is-on .u013-sub span:first-child{transform:translateY(-100%);opacity:0}
.u013.is-on .u013-sub span+span{transform:none;opacity:1}

/* Lucian #017 Tilting value bubble slider · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#017 */
.u017{position:relative;width:100%;max-width:330px;height:auto;margin:0 auto;display:flex;flex-direction:column;justify-content:center;padding:6px 22px 8px}
.u017-head{display:flex;align-items:baseline;justify-content:space-between;margin-bottom:58px}
.u017-head b{font-size:16px;font-weight:720;letter-spacing:-.02em}
.u017-head span{font-size:13px;color:var(--ux-ink-3)}
.u017-track{position:relative;height:12px;border-radius:999px;background:var(--ux-surface-3);box-shadow:inset 0 1px 2px rgba(0,0,0,.08);cursor:pointer;touch-action:none}
.u017-fill{position:absolute;left:0;top:0;bottom:0;width:calc(var(--v) * 100%);border-radius:inherit;background:linear-gradient(90deg,#b98a3e,#ffcf7a)}
.u017-fill::after{content:"";position:absolute;inset:0;border-radius:inherit;background:linear-gradient(180deg,rgba(255,255,255,.35),transparent 60%)}
.u017-thumb{position:absolute;left:calc(var(--v) * 100%);top:50%;width:32px;height:32px;margin:-16px 0 0 -16px;border-radius:50%;background:#fff;cursor:grab;box-shadow:0 0 0 3px var(--ux-accent),0 8px 18px -6px rgba(0,0,0,.5);transition:transform .35s var(--ux-spring),box-shadow .3s var(--ux-ease)}
.u017-thumb:hover{transform:scale(1.08)}
.u017.is-drag .u017-thumb{cursor:grabbing;transform:scale(1.15);box-shadow:0 0 0 3px var(--ux-accent),0 0 0 10px color-mix(in srgb,var(--ux-accent) 18%,transparent),0 8px 18px -6px rgba(0,0,0,.5)}
.u017-thumb:focus-visible{outline:none;box-shadow:0 0 0 3px var(--ux-accent),0 0 0 8px color-mix(in srgb,var(--ux-accent) 35%,transparent)}
.u017-bub{position:absolute;left:calc(var(--v) * 100%);bottom:28px;transform-origin:50% 100%;transform:translateX(-50%) rotate(var(--tilt,0deg)) scale(var(--bs,1));transition:transform .55s var(--ux-spring);pointer-events:none}
.u017.is-drag .u017-bub{--bs:1.1;transition:transform .12s linear}
.u017-bub span{display:block;padding:9px 14px;border-radius:14px;background:var(--ux-ink);color:var(--ux-page);font-size:16px;font-weight:760;letter-spacing:-.02em;white-space:nowrap;font-variant-numeric:tabular-nums;box-shadow:0 12px 24px -12px var(--ux-shadow-strong)}
.u017-bub::after{content:"";position:absolute;left:50%;bottom:-5px;width:12px;height:12px;margin-left:-6px;border-radius:2px;background:var(--ux-ink);transform:rotate(45deg)}
.u017-ticks{display:flex;justify-content:space-between;margin-top:18px;font-size:12px;font-weight:600;color:var(--ux-ink-3);font-variant-numeric:tabular-nums}
.u017-ticks span{position:relative;transition:color .3s var(--ux-ease)}
.u017-ticks span.on{color:var(--ux-ink)}
.u017-ticks span::before{content:"";position:absolute;left:50%;top:-10px;width:2px;height:5px;margin-left:-1px;border-radius:1px;background:currentColor;opacity:.6}

/* Lucian #479 Color picker · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#479 */
.u479{position:relative;width:100%;max-width:340px;height:auto;margin:0 auto;padding:2px 0;display:grid;place-items:center}
.u479-c{position:relative;width:284px;max-width:100%;padding:14px;border-radius:20px;background:var(--ux-surface);background:light-dark(var(--ux-surface),var(--ux-surface-2));box-shadow:0 0 0 1px var(--ux-line),0 1px 2px var(--ux-shadow),0 22px 44px -26px var(--ux-shadow-strong)}
.u479-sv{position:relative;height:140px;border-radius:12px;background:linear-gradient(0deg,#000000,rgba(0,0,0,0)),linear-gradient(90deg,#FFFFFF,var(--u479-hc,#4D2EFF));box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);cursor:crosshair;touch-action:none}
.u479-hue{position:relative;height:14px;margin-top:14px;border-radius:7px;background:linear-gradient(90deg,#FF0000,#FFFF00 16.67%,#00FF00 33.33%,#00FFFF 50%,#0000FF 66.67%,#FF00FF 83.33%,#FF0000);box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);cursor:pointer;touch-action:none}
.u479-h{position:absolute;left:calc(var(--u479-x) * 100%);top:calc(var(--u479-y) * 100%);width:22px;height:22px;margin:-11px 0 0 -11px;border-radius:50%;background:var(--u479-c);box-shadow:0 0 0 3px #FFFFFF,0 0 0 4px rgba(0,0,0,.18),0 4px 10px rgba(0,0,0,.35);outline:none;transform:scale(var(--u479-k,1));transition:left .55s cubic-bezier(.34,1.45,.5,1),top .55s cubic-bezier(.34,1.45,.5,1),transform .45s cubic-bezier(.34,1.9,.5,1);cursor:grab}
.u479-hue .u479-h{top:50%}
.u479-h.is-press{--u479-k:1.28}
.u479-h.is-drag{transition:transform .45s cubic-bezier(.34,1.9,.5,1);cursor:grabbing}
.u479-h:focus-visible{box-shadow:0 0 0 3px #FFFFFF,0 0 0 5px var(--ux-accent),0 4px 10px rgba(0,0,0,.35)}
.u479-row{display:flex;align-items:center;gap:8px;margin-top:14px;padding-right:2px}
.u479-pv{flex:none;display:grid;place-items:center;width:44px;height:32px;border-radius:10px;background:var(--u479-c);color:var(--u479-fg,#FFFFFF);font-size:14px;font-weight:800;letter-spacing:-.02em;box-shadow:inset 0 0 0 1px rgba(0,0,0,.08);transition:color .25s}
.u479-hx{position:relative;flex:1;min-width:0}
.u479-hx span{position:absolute;left:9px;top:50%;margin-top:-8px;font-size:13px;line-height:16px;font-weight:600;color:var(--ux-ink-3);pointer-events:none}
.u479-hx input{width:100%;height:32px;padding:0 4px 0 21px;border:0;border-radius:10px;background:var(--ux-surface-2);background:light-dark(var(--ux-surface-2),var(--ux-surface));box-shadow:inset 0 0 0 1px var(--ux-line-2);font-size:13px;font-weight:650;letter-spacing:.02em;color:var(--ux-ink);font-variant-numeric:tabular-nums;text-transform:uppercase;outline:none;transition:box-shadow .2s}
.u479-hx input:focus{box-shadow:inset 0 0 0 1px var(--ux-accent),0 0 0 3px var(--ux-accent-soft)}
.u479 .u479-hx input:focus-visible{outline:none}
.u479-hx.is-bad{animation:u479-shake .38s cubic-bezier(.36,.07,.19,.97)}
.u479-hx.is-bad input{box-shadow:inset 0 0 0 1px var(--ux-danger)}
@keyframes u479-shake{25%,75%{transform:translateX(-3px)}50%{transform:translateX(3px)}}
.u479-sws{display:flex;gap:7px;margin:0;padding:0;list-style:none}
.u479-sw{position:relative;width:21px;height:21px;padding:0;border:0;border-radius:50%;background:var(--u479-s);box-shadow:inset 0 0 0 1px rgba(0,0,0,.1);transition:transform .4s cubic-bezier(.34,1.8,.5,1)}
.u479-sw:hover{transform:scale(1.15)}
.u479-sw:active{transform:scale(.9);transition-duration:.1s}
.u479-sw::after{content:"";position:absolute;inset:-3.5px;border-radius:50%;box-shadow:0 0 0 1.5px var(--u479-s);opacity:0;transform:scale(.7);transition:opacity .2s,transform .4s cubic-bezier(.34,1.8,.5,1)}
.u479-sw[aria-pressed="true"]::after{opacity:1;transform:none}
.u479 .u479-sw:focus-visible{outline:2px solid var(--ux-accent);outline-offset:5px}

/* Lucian #435 Toast notifications · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#435 */
.u435.lx-toast{position:fixed;left:50%;bottom:0;transform:translateX(-50%);width:min(360px,calc(100vw - 12px));height:0;z-index:40;pointer-events:none}
.u435.lx-toast .u435-rg{pointer-events:none}
.u435.lx-toast.is-live .u435-rg{pointer-events:auto}
.u435-rg{position:absolute;left:22px;right:22px;bottom:20px;height:76px}
.u435-t{position:absolute;left:0;right:0;bottom:0;height:56px;display:flex;align-items:center;gap:11px;padding:0 8px 0 14px;border-radius:16px;background:var(--ux-surface);background:light-dark(var(--ux-surface),var(--ux-surface-2));box-shadow:0 0 0 1px var(--ux-line-2),0 14px 30px -14px var(--ux-shadow-strong),0 2px 6px -2px var(--ux-shadow);transform-origin:50% 100%;transform:translate3d(var(--x,0px),var(--y,0px),0) scale(var(--s,1));opacity:var(--o,1);transition:transform .62s cubic-bezier(.3,1.42,.52,1),opacity .3s var(--ux-ease);touch-action:pan-y;user-select:none;-webkit-user-select:none;cursor:grab}
.u435-t.is-drag{transition:opacity .3s var(--ux-ease);cursor:grabbing}
.u435-t>*{transition:opacity .25s var(--ux-ease)}
.u435-t.is-back>*{opacity:0}
.u435-ic{position:relative;flex:none;width:22px;height:22px}
.u435-ic>span{position:absolute;inset:0;border-radius:50%;display:grid;place-items:center;transition:opacity .25s var(--ux-ease),transform .45s cubic-bezier(.34,1.6,.5,1)}
.u435-ic .ok{background:var(--ux-mint);color:var(--ux-surface)}
.u435-ic .bk{background:var(--ux-surface-3);color:var(--ux-ink-2);opacity:0;transform:scale(.4) rotate(-90deg)}
.u435-ic svg{width:13px;height:13px;fill:none;stroke:currentColor;stroke-width:2.8;stroke-linecap:round;stroke-linejoin:round}
.u435-ic .ok path{stroke-dasharray:18;stroke-dashoffset:18;animation:u435-draw .4s var(--ux-ease) .22s forwards}
.u435-t.is-in .u435-ic .ok{animation:u435-pop .5s cubic-bezier(.34,1.7,.5,1) .08s both}
@keyframes u435-draw{to{stroke-dashoffset:0}}
@keyframes u435-pop{from{transform:scale(.3)}}
.u435-tx{flex:1;min-width:0;display:grid}
.u435-tx b{grid-area:1/1;font-size:13.5px;font-weight:600;letter-spacing:-.01em;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;transition:opacity .25s var(--ux-ease),transform .35s var(--ux-ease),filter .25s var(--ux-ease)}
.u435-tx b+b{opacity:0;transform:translateY(7px);filter:blur(3px)}
.u435-x{flex:none;width:26px;height:26px;padding:0;border:0;border-radius:8px;display:grid;place-items:center;background:none;color:var(--ux-ink-3);transition:background-color .15s,color .15s}
.u435-x:hover{background:var(--ux-surface-2);color:var(--ux-ink)}
.u435-x svg{width:12px;height:12px;fill:none;stroke:currentColor;stroke-width:2.4;stroke-linecap:round}
.u435 .u435-x:focus-visible{outline:2px solid var(--ux-accent);outline-offset:1px}
.u435-pb{position:absolute;left:16px;right:16px;bottom:0;height:2px;border-radius:2px;overflow:hidden}
.u435-pb i{display:block;height:100%;border-radius:inherit;background:var(--ux-mint);opacity:.75;transform-origin:0 50%;animation:u435-pb linear forwards}
@keyframes u435-pb{from{transform:scaleX(1)}to{transform:scaleX(0)}}
.u435-rg.is-paused .u435-pb i{animation-play-state:paused}
.u435-t.is-err .u435-ic .ok{background:var(--ux-danger);color:var(--ux-surface)}
.u435-t.is-err .u435-ic .ok path{stroke-dasharray:30;stroke-dashoffset:30}
.u435-t.is-err .u435-pb i{background:var(--ux-danger)}
@media (prefers-reduced-motion:reduce){.u435-pb{display:none}}

/* Lucian #433 Checkbox, radio and switch · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#433 */
.u433-cb{position:relative;flex:none;width:26px;height:26px;display:grid;place-items:center;padding:0;border:0;border-radius:8px;background:var(--ux-surface-2);color:var(--ux-accent-ink);box-shadow:inset 0 0 0 1.75px var(--ux-line-2);transition:background-color .2s var(--ux-ease),box-shadow .2s var(--ux-ease)}
.u433-cb:hover{box-shadow:inset 0 0 0 1.75px color-mix(in srgb,var(--ux-ink) 40%,transparent)}
.u433-cb:active{transform:scale(.88);transition:transform .1s var(--ux-ease)}
.u433-cb svg{width:16px;height:16px;fill:none;stroke:currentColor;stroke-width:3;stroke-linecap:round;stroke-linejoin:round}
.u433-cb .u433-chk{stroke-dasharray:22;stroke-dashoffset:22;transition:stroke-dashoffset .12s var(--ux-ease)}
.u433-cb .u433-dash{display:none;stroke-dasharray:none;stroke-dashoffset:0}
.u433-cb[aria-checked="true"]{background:var(--ux-accent);box-shadow:inset 0 0 0 1.75px var(--ux-accent);animation:u433-bounce .5s cubic-bezier(.3,1.6,.5,1)}
.u433-cb[aria-checked="true"] .u433-chk{stroke-dashoffset:0;transition:stroke-dashoffset .32s var(--ux-ease) .08s}
.u433-cb[aria-checked="mixed"]{background:var(--ux-accent);box-shadow:inset 0 0 0 1.75px var(--ux-accent)}
.u433-cb[aria-checked="mixed"] .u433-chk{display:none}
.u433-cb[aria-checked="mixed"] .u433-dash{display:block}
@keyframes u433-bounce{0%{transform:scale(.8)}45%{transform:scale(1.14)}100%{transform:none}}
.u433-cb:focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.strip .lx-cb{position:absolute;right:6px;top:6px;width:22px;height:22px;border-radius:7px;z-index:2}
.strip .lx-cb svg{width:14px;height:14px}
.u433-all{display:inline-flex;align-items:center;gap:6px;margin-left:auto;background:none;border:0;padding:4px 2px;color:var(--ux-ink-2);font-size:12px;font-weight:600;font-family:inherit;cursor:pointer;flex:none}
.u433-all .u433-cb{width:20px;height:20px;border-radius:6px}
.u433-all .u433-cb svg{width:13px;height:13px}
.u433-all:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px;border-radius:8px}

/* Lucian #019 Interest chips multi-select · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#019 */
.u019-chip{display:inline-flex;align-items:center;height:42px;padding:0 16px;border:0;border-radius:999px;background:var(--ux-surface);color:var(--ux-ink-2);font-size:14.5px;font-weight:640;font-family:inherit;cursor:pointer;box-shadow:inset 0 0 0 1px var(--ux-line-2);transition:background-color .35s var(--ux-ease),color .3s var(--ux-ease),box-shadow .3s var(--ux-ease),padding .45s var(--ux-spring),transform .4s var(--ux-spring)}
.u019-chip:hover{color:var(--ux-ink);box-shadow:inset 0 0 0 1px var(--ux-ink-3)}
.u019-chip:active{transform:scale(.94)}
.u019-chip:focus-visible{outline:2px solid var(--ux-accent);outline-offset:3px}
.u019-chip i{display:grid;place-items:center;width:0;height:18px;margin-right:0;overflow:hidden;opacity:0;transition:width .45s var(--ux-spring),margin .45s var(--ux-spring),opacity .25s var(--ux-ease)}
.u019-chip svg{width:16px;height:16px;flex:none;fill:none;stroke:currentColor;stroke-width:2.6;stroke-linecap:round;stroke-linejoin:round}
.u019-chip[aria-pressed="true"]{background:var(--ux-ink);color:var(--ux-page);box-shadow:0 10px 18px -12px var(--ux-shadow-strong);padding-left:12px}
.u019-chip[aria-pressed="true"] i{width:18px;margin-right:6px;opacity:1}
.efGrid .u019-chip{width:100%;height:34px;min-width:0;padding:0 10px;font-size:11.5px;font-weight:600;justify-content:flex-start;gap:0;line-height:1.2}
.efGrid .u019-chip span{overflow:hidden;text-overflow:ellipsis;white-space:nowrap;min-width:0}
.efGrid .u019-chip[aria-pressed="true"]{padding-left:8px}
.efGrid .u019-chip[aria-pressed="true"] i{width:15px;margin-right:4px}
.efGrid .u019-chip svg{width:14px;height:14px}

/* Lucian #438 Loading to done button · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#438 */
.u438-b{--w:auto;position:relative;width:var(--w);height:30px;padding:0;border:0;border-radius:15px;background:var(--ux-surface-2);color:#cfc7b4;font-size:12px;font-weight:600;letter-spacing:-.01em;box-shadow:inset 0 0 0 1px #3b382d;cursor:pointer;transform:scale(var(--k,1));transition:width .46s cubic-bezier(.65,0,.35,1),background-color .35s var(--ux-ease),box-shadow .3s var(--ux-ease),transform .5s cubic-bezier(.34,1.7,.5,1)}
.u438-b.lx-re{margin-left:auto;flex:none}
.u438-b:hover{--k:1.02}
.u438-b.is-down{--k:.93}
.u438 .u438-b:focus-visible{outline:2px solid var(--ux-accent);outline-offset:4px}
.u438-l{display:block;padding:0;white-space:nowrap;transition:opacity .22s var(--ux-ease),filter .22s var(--ux-ease),transform .3s var(--ux-ease)}
.u438-b[data-s="busy"] .u438-l,.u438-b[data-s="ok"] .u438-l{opacity:0;filter:blur(4px);transform:scale(.9)}
.u438-sp,.u438-ck{position:absolute;left:50%;top:50%;width:16px;height:16px;margin:-8px 0 0 -8px;opacity:0;transform:scale(.4);transition:opacity .2s var(--ux-ease),transform .4s cubic-bezier(.34,1.6,.5,1);pointer-events:none}
.u438-sp{border-radius:50%;border:2.2px solid color-mix(in srgb,currentColor 28%,transparent);border-top-color:currentColor;animation:u438-spin .75s linear infinite}
@keyframes u438-spin{to{rotate:360deg}}
.u438-b[data-s="busy"] .u438-sp{opacity:1;transform:none;transition-delay:.22s}
.u438-ck{fill:none;stroke:currentColor;stroke-width:2.8;stroke-linecap:round;stroke-linejoin:round}
.u438-ck path{stroke-dasharray:20;stroke-dashoffset:20;transition:stroke-dashoffset .38s var(--ux-ease) .12s}
.u438-b[data-s="ok"]{background:var(--ux-mint);color:var(--ux-accent-ink);box-shadow:0 1px 0 rgba(255,255,255,.2) inset,0 10px 24px -12px var(--ux-mint),0 2px 4px -2px var(--ux-shadow);animation:u438-pop .5s cubic-bezier(.34,1.7,.5,1)}
@keyframes u438-pop{40%{transform:scale(1.12)}}
.u438-b[data-s="ok"] .u438-ck{opacity:1;transform:none}
.u438-b[data-s="ok"] .u438-ck path{stroke-dashoffset:0}
.u438-ring{position:absolute;inset:0;border-radius:inherit;box-shadow:0 0 0 2px var(--ux-mint);opacity:0;pointer-events:none}
.u438-b[data-s="ok"] .u438-ring{animation:u438-ring .7s var(--ux-ease) .1s}
@keyframes u438-ring{0%{opacity:.7;transform:scale(1)}100%{opacity:0;transform:scale(1.7)}}
.u438-live{position:absolute;width:1px;height:1px;overflow:hidden;clip-path:inset(50%);white-space:nowrap}

/* Lucian #090 Error widget that plugs back in · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#090 */
.u090.lx-offcard{position:relative;width:100%;height:auto;max-width:100%;display:flex;flex-direction:column;padding:16px;border-radius:20px;background:var(--panel);box-shadow:0 0 0 1px var(--ux-line),0 20px 44px -30px var(--ux-shadow-strong);overflow:hidden}
.u090.lx-offcard[hidden]{display:none}
.u090-h{display:flex;align-items:center;gap:10px;height:38px}
.u090-h i{width:34px;height:34px;border-radius:11px;display:grid;place-items:center;background:var(--ux-surface-2);color:var(--ux-ink-2)}
.u090-h i svg{width:17px;height:17px;fill:none;stroke:currentColor;stroke-width:2;stroke-linecap:round}
.u090-h b{font-size:16px;font-weight:850;letter-spacing:-.03em}
.u090-pill{margin-left:auto;height:26px;padding:0 10px;border-radius:999px;display:inline-flex;align-items:center;gap:6px;background:color-mix(in srgb,var(--c) 14%,transparent);color:var(--c);font-size:12px;font-weight:800;white-space:nowrap;transition:color .35s,background-color .35s}
.u090-pill::before{content:"";width:7px;height:7px;border-radius:50%;background:currentColor}
.u090-stage{position:relative;flex:none;margin:6px 0 12px;min-height:250px}
.u090-err{position:absolute;inset:0;display:flex;flex-direction:column;align-items:center;justify-content:center;text-align:center}
.u090-plug{width:220px;height:70px;overflow:visible}
.u090-cord{fill:none;stroke:var(--ux-ink-3);stroke-width:4;stroke-linecap:round}
.u090-pr{stroke:var(--ux-ink-2);stroke-width:4.5;stroke-linecap:round}
.u090-bd{fill:var(--ux-ink)}
.u090-hole{stroke:var(--ux-surface);stroke-width:3;stroke-linecap:round}
.u090-led{fill:var(--ux-danger);transition:fill .3s}
.u090-L,.u090-R{transition:transform .55s var(--ux-spring)}
.u090-L{transform:translateX(-10px)}
.u090-R{transform:translateX(8px)}
.u090.lx-offcard[data-s="try"] .u090-L{transform:translateX(9px);animation:u090-jig .28s .5s ease-in-out infinite}
.u090.lx-offcard[data-s="try"] .u090-R{transform:translateX(-2px)}
.u090.lx-offcard[data-s="try"] .u090-led{fill:var(--ux-warn);animation:u090-blink .5s steps(1) infinite}
.u090.lx-offcard[data-s="ok"] .u090-L{transform:translateX(16px)}
.u090.lx-offcard[data-s="ok"] .u090-R{transform:translateX(-4px)}
.u090.lx-offcard[data-s="ok"] .u090-led{fill:var(--ux-mint)}
@keyframes u090-jig{50%{transform:translateX(6px)}}
@keyframes u090-blink{50%{fill:var(--ux-surface-3)}}
.u090-spark{stroke:var(--ux-warn);stroke-width:2.6;stroke-linecap:round;opacity:0;transform-box:fill-box;transform-origin:50% 50%}
.u090.lx-offcard.zap .u090-spark{animation:u090-zap .55s var(--ux-ease)}
@keyframes u090-zap{0%{opacity:1;transform:scale(.4)}60%{opacity:1}100%{opacity:0;transform:scale(1.25)}}
.u090-t{margin:16px 0 0;font-size:17px;font-weight:850;letter-spacing:-.035em}
.u090-s{margin:5px 0 0;font-size:13px;font-weight:600;line-height:1.5;color:var(--ux-ink-3)}
.u090-at{display:flex;align-items:center;gap:8px;margin-top:14px;font-size:12.5px;font-weight:750;color:var(--ux-ink-2);font-variant-numeric:tabular-nums}
.u090-dots{display:flex;gap:4px}
.u090-dots i{width:18px;height:6px;border-radius:3px;background:var(--ux-surface-3);transition:background-color .3s}
.u090-dots i.f{background:var(--ux-danger)}
.u090-dots i.cur{background:var(--ux-warn);animation:u090-cur .7s ease-in-out infinite}
.u090-dots i.ok{background:var(--ux-mint)}
@keyframes u090-cur{50%{opacity:.4}}
.u090-go{position:relative;display:flex;align-items:center;justify-content:center;gap:9px;height:50px;border:0;border-radius:16px;background:var(--ux-ink);color:var(--ux-page);font-size:14.5px;font-weight:760;font-family:inherit;cursor:pointer;transition:transform .3s var(--ux-spring),opacity .3s}
.u090-go:active{transform:scale(.97)}
.u090-go[aria-disabled="true"]{opacity:.55}
.u090-ring{width:20px;height:20px;transform:rotate(-90deg);transition:width .3s,margin .3s}
.u090-ring circle{fill:none;stroke-width:2.6;stroke-linecap:round}
.u090-ring circle:first-child{stroke:color-mix(in srgb,var(--ux-page) 25%,transparent)}
.u090-ring circle+circle{stroke:var(--ux-page);stroke-dasharray:100}
.u090.lx-offcard[data-s="try"] .u090-ring{animation:u090-spin .8s linear infinite}
.u090.lx-offcard[data-s="try"] .u090-ring circle+circle{stroke-dasharray:28 72;stroke-dashoffset:0!important;transition:none!important}
@keyframes u090-spin{to{transform:rotate(270deg)}}
.u090-go:focus-visible{outline:2px solid var(--ux-accent);outline-offset:2px}
</style></head><body>
<div id="app">
<header>
  <a id="back" href="/">‹ Drop</a>
  <b>灯带</b>
  <span id="stat">连接中…</span>
  <!-- Lucian UX/UI Prompt #438 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#438 -->
  <button id="reBtn" class="ux u438-b lx-re" type="button" data-s="idle" title="重连灯带；有离线灯带时会自动扫描并按广播名改绑">
    <span class="u438-l">重连</span>
    <i class="u438-sp" aria-hidden="true"></i>
    <svg class="u438-ck" viewBox="0 0 24 24" aria-hidden="true"><path d="m5.5 12.5 4.5 4.5 8.5-9.5"/></svg>
    <i class="u438-ring" aria-hidden="true"></i>
  </button>
  <span class="u438-live" id="reLive" role="status"></span>
</header>
<main>
  <!-- Lucian UX/UI Prompt #090 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#090 -->
  <div id="offCard" class="ux u090 lx-offcard" data-s="wait" hidden>
    <div class="u090-h"><i aria-hidden="true"><svg viewBox="0 0 17 17"><path d="M3 14V9M8.5 14V4M14 14v-7"/></svg></i><b>灯带服务</b><span class="u090-pill" role="status" style="--c:var(--ux-danger)">未运行</span></div>
    <div class="u090-stage">
      <div class="u090-err">
        <svg class="u090-plug" viewBox="0 0 220 70" aria-hidden="true">
          <g class="u090-L"><path class="u090-cord" d="M-14 54C24 54 40 35 72 35"/><path class="u090-pr" d="M100 28h14M100 42h14"/><rect class="u090-bd" x="68" y="19" width="34" height="32" rx="8"/></g>
          <g class="u090-spark"><path d="M121 20l-2-7M129 24l5-5M113 24l-5-5M121 50l-2 7M129 46l5 5M113 46l-5 5"/></g>
          <g class="u090-R"><rect class="u090-bd" x="124" y="17" width="38" height="36" rx="9"/><path class="u090-hole" d="M124 28h6M124 42h6"/><circle class="u090-led" cx="153" cy="25" r="3"/><path class="u090-cord" d="M162 35C188 35 194 16 236 16"/></g>
        </svg>
        <p class="u090-t">灯带服务未运行</p>
        <p class="u090-s">正在等待灯带服务恢复</p>
        <div class="u090-at"><span class="u090-dots" aria-hidden="true"><i class="f"></i><i></i><i></i></span><span class="u090-cd" aria-live="polite"></span></div>
      </div>
    </div>
    <button class="u090-go" type="button"><svg class="u090-ring" viewBox="0 0 20 20" aria-hidden="true"><circle cx="10" cy="10" r="8"/><circle cx="10" cy="10" r="8" pathLength="100"/></svg><span>立即重试</span></button>
  </div>
  <section class="card">
    <div class="ch"><b>选择灯带</b><span class="hint">颜色/亮度/开关作用于选中的灯带</span><button class="u433-all" id="allBtn" type="button" role="checkbox" aria-checked="false" aria-label="全选灯带"><span class="u433-cb" aria-hidden="true"><svg viewBox="0 0 24 24"><path class="u433-chk" d="m5.5 12.5 4 4 9-9.5"/><path class="u433-dash" d="M6.5 12h11"/></svg></span><span>全选</span></button></div>
    <div id="strips" class="strips"></div>
  </section>
  <section class="card">
    <div class="ch"><b>调色盘</b><span id="hexNow" class="mono">#ffd9a8</span></div>
    <!-- Lucian UX/UI Prompt #479 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#479 -->
    <div class="ux u479">
      <section class="u479-c">
        <div class="u479-sv"><span class="u479-h" role="slider" tabindex="0" aria-label="饱和度和明度"></span></div>
        <div class="u479-hue"><span class="u479-h" role="slider" tabindex="0" aria-label="色相" aria-valuemin="0" aria-valuemax="360"></span></div>
        <div class="u479-row">
          <span class="u479-pv" role="img" aria-label="预览">Aa</span>
          <label class="u479-hx"><span aria-hidden="true">#</span><input type="text" maxlength="7" spellcheck="false" autocomplete="off" aria-label="HEX 颜色值"></label>
          <ul class="u479-sws" aria-label="色板">
            <li><button type="button" class="u479-sw" style="--u479-s:#ffd9a8" data-hex="FFD9A8" aria-label="暖白 #FFD9A8"></button></li>
            <li><button type="button" class="u479-sw" style="--u479-s:#ff4d8d" data-hex="FF4D8D" aria-label="玫瑰 #FF4D8D"></button></li>
            <li><button type="button" class="u479-sw" style="--u479-s:#23b5d3" data-hex="23B5D3" aria-label="湖蓝 #23B5D3"></button></li>
            <li><button type="button" class="u479-sw" style="--u479-s:#3ddc84" data-hex="3DDC84" aria-label="森林绿 #3DDC84"></button></li>
          </ul>
        </div>
      </section>
    </div>
    <script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var sv = root.querySelector('.u479-sv'), hue = root.querySelector('.u479-hue');
  var hs = sv.querySelector('.u479-h'), hh = hue.querySelector('.u479-h'), pv = root.querySelector('.u479-pv');
  var hxw = root.querySelector('.u479-hx'), hx = hxw.querySelector('input'), sws = [].slice.call(root.querySelectorAll('.u479-sw'));
  var T = { s: '饱和度 ', v: '，明度 ' };
  var H = 0, S = 0, V = 0, active = false;
  function hsv2rgb(h, s, v) {
    var f = function (n) { var k = (n + h / 60) % 6; return v - v * s * Math.max(0, Math.min(k, 4 - k, 1)); };
    return [f(5), f(3), f(1)].map(function (x) { return Math.round(x * 255); });
  }
  function rgb2hsv(r, g, b) {
    r /= 255; g /= 255; b /= 255;
    var mx = Math.max(r, g, b), mn = Math.min(r, g, b), d = mx - mn, h = 0;
    if (d) h = mx === r ? ((g - b) / d) % 6 : mx === g ? (b - r) / d + 2 : (r - g) / d + 4;
    return [(h * 60 + 360) % 360, mx ? d / mx : 0, mx];
  }
  function hex(rgb) { return rgb.map(function (x) { return ('0' + x.toString(16)).slice(-2); }).join('').toUpperCase(); }
  function lum(rgb) { var c = rgb.map(function (x) { x /= 255; return x <= 0.03928 ? x / 12.92 : Math.pow((x + 0.055) / 1.055, 2.4); }); return 0.2126 * c[0] + 0.7152 * c[1] + 0.0722 * c[2]; }
  function draw(fromInput, emit) {
    var rgb = hsv2rgb(H, S, V), h6 = hex(rgb), c = '#' + h6;
    root.style.setProperty('--u479-c', c);
    sv.style.setProperty('--u479-hc', '#' + hex(hsv2rgb(H, 1, 1)));
    hs.style.setProperty('--u479-x', S.toFixed(4)); hs.style.setProperty('--u479-y', (1 - V).toFixed(4));
    hh.style.setProperty('--u479-x', (H / 360).toFixed(4));
    hh.style.setProperty('--u479-c', '#' + hex(hsv2rgb(H, 1, 1)));
    var L = lum(rgb);
    pv.style.setProperty('--u479-fg', (L + 0.05) / 0.05 > 1.05 / (L + 0.05) ? '#16151B' : '#FFFFFF');
    if (!fromInput) hx.value = h6;
    hs.setAttribute('aria-valuetext', T.s + Math.round(S * 100) + '%' + T.v + Math.round(V * 100) + '%');
    hh.setAttribute('aria-valuenow', String(Math.round(H)));
    sws.forEach(function (b) { b.setAttribute('aria-pressed', String(b.dataset.hex === h6)); });
    if (emit && window.__onPick) window.__onPick(rgb, c);
  }
  function setHex(h6, fromInput, silent) {
    var m = /^#?([0-9a-f]{3}|[0-9a-f]{6})$/i.exec(h6);
    if (!m) return false;
    var s = m[1].length === 3 ? m[1].replace(/./g, '$&$&') : m[1];
    var hsv = rgb2hsv(parseInt(s.slice(0, 2), 16), parseInt(s.slice(2, 4), 16), parseInt(s.slice(4, 6), 16));
    if (hsv[1] > 0 && hsv[2] > 0) H = hsv[0];
    S = hsv[1]; V = hsv[2];
    draw(fromInput, !silent);
    return true;
  }
  function dragger(area, handle, apply) {
    var on = false, x0 = 0, y0 = 0;
    function at(e) { var r = area.getBoundingClientRect(); apply(Math.max(0, Math.min(1, (e.clientX - r.left) / r.width)), Math.max(0, Math.min(1, (e.clientY - r.top) / r.height))); draw(false, true); }
    area.addEventListener('pointerdown', function (e) {
      if (e.button !== 0) return;
      on = true; active = true; x0 = e.clientX; y0 = e.clientY;
      handle.classList.add('is-press');
      try { area.setPointerCapture(e.pointerId); } catch (er) {  }
      at(e);
      handle.focus({ preventScroll: true });
      e.preventDefault();
    });
    area.addEventListener('pointermove', function (e) {
      if (!on) return;
      if (Math.abs(e.clientX - x0) + Math.abs(e.clientY - y0) > 3) handle.classList.add('is-drag');
      at(e);
    });
    function end() { if (!on) return; on = false; active = false; handle.classList.remove('is-press', 'is-drag'); }
    area.addEventListener('pointerup', end);
    area.addEventListener('pointercancel', end);
    area.addEventListener('lostpointercapture', end);
  }
  dragger(sv, hs, function (x, y) { S = x; V = 1 - y; });
  dragger(hue, hh, function (x) { H = Math.min(359.9, x * 360); });
  function keys(e, step) {
    var k = e.shiftKey ? 10 : 1, d = { ArrowLeft: [-k, 0], ArrowRight: [k, 0], ArrowUp: [0, k], ArrowDown: [0, -k] }[e.key];
    if (!d && e.key !== 'Home' && e.key !== 'End') return null;
    e.preventDefault();
    return d || (e.key === 'Home' ? [-1000, -1000] : [1000, 1000]);
  }
  hs.addEventListener('keydown', function (e) {
    var d = keys(e); if (!d) return;
    S = Math.max(0, Math.min(1, S + d[0] / 100)); V = Math.max(0, Math.min(1, V + d[1] / 100)); draw(false, true);
  });
  hh.addEventListener('keydown', function (e) {
    var d = keys(e); if (!d) return;
    H = Math.max(0, Math.min(359, H + d[0] + d[1])); draw(false, true);
  });
  hx.addEventListener('input', function () { hxw.classList.remove('is-bad'); if (/^#?[0-9a-f]{6}$/i.test(hx.value.trim())) setHex(hx.value.trim(), true, false); });
  function commit() {
    if (!setHex(hx.value.trim(), false, false)) { hxw.classList.remove('is-bad'); void hxw.offsetWidth; hxw.classList.add('is-bad'); draw(false, false); }
  }
  hx.addEventListener('keydown', function (e) { if (e.key === 'Enter') { e.preventDefault(); commit(); } });
  hx.addEventListener('focus', function () { active = true; });
  hx.addEventListener('blur', function () { active = false; commit(); });
  sws.forEach(function (b) { b.addEventListener('click', function () { setHex(b.dataset.hex, false, false); }); });
  window.__picker = {
    setHex: function (h, silent) { return setHex(h, false, silent !== false); },
    isActive: function () { return active; },
    get: function () { return '#' + hex(hsv2rgb(H, S, V)); }
  };
  setHex('FFD9A8', false, true);
})();
    </script>
    <div id="presets" class="presets"></div>
    <!-- Lucian UX/UI Prompt #017 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#017 -->
    <div class="ux u017" data-key="level" data-min="1" data-max="100" data-step="1" data-unit="%" data-ticks="1,25,50,75,100" data-value="60" style="--v:.6">
      <div class="u017-head"><b>亮度</b><span>1–100%</span></div>
      <div class="u017-track">
        <span class="u017-fill" aria-hidden="true"></span>
        <span class="u017-bub" aria-hidden="true"><span class="u017-val">60%</span></span>
        <span class="u017-thumb" role="slider" tabindex="0" aria-label="亮度" aria-valuemin="1" aria-valuemax="100" aria-valuenow="60" aria-valuetext="60%"></span>
      </div>
      <div class="u017-ticks" aria-hidden="true"><span>1</span><span>25</span><span>50</span><span>75</span><span>100</span></div>
    </div>
    <!-- Lucian UX/UI Prompt #017 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#017 -->
    <div class="ux u017" data-key="speed" data-min="1" data-max="100" data-step="1" data-unit="%" data-ticks="1,25,50,75,100" data-value="60" style="--v:.6">
      <div class="u017-head"><b>速度</b><span>1–100%</span></div>
      <div class="u017-track">
        <span class="u017-fill" aria-hidden="true"></span>
        <span class="u017-bub" aria-hidden="true"><span class="u017-val">60%</span></span>
        <span class="u017-thumb" role="slider" tabindex="0" aria-label="速度" aria-valuemin="1" aria-valuemax="100" aria-valuenow="60" aria-valuetext="60%"></span>
      </div>
      <div class="u017-ticks" aria-hidden="true"><span>1</span><span>25</span><span>50</span><span>75</span><span>100</span></div>
    </div>
    <script>
(function () {
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  function init(root) {
    if (!root || root.__u017) return;
    root.__u017 = true;
    var key = root.getAttribute('data-key') || '';
    var MIN = Number(root.getAttribute('data-min'));
    if (isNaN(MIN)) MIN = 0;
    var MAX = Number(root.getAttribute('data-max'));
    if (isNaN(MAX) || MAX <= MIN) MAX = 100;
    var STEP = Number(root.getAttribute('data-step')) || 1;
    var UNIT = root.getAttribute('data-unit') || '';
    var track = root.querySelector('.u017-track');
    var thumb = root.querySelector('.u017-thumb');
    var bub = root.querySelector('.u017-bub');
    var out = root.querySelector('.u017-val');
    var ticks = Array.prototype.slice.call(root.querySelectorAll('.u017-ticks span'));
    var marks = (root.getAttribute('data-ticks') || '').split(',').map(function (s) { return Number(s.trim()); }).filter(function (n) { return !isNaN(n); });
    if (!marks.length) {
      marks = [0, .25, .5, .75, 1].map(function (p) { return Math.round((MIN + (MAX - MIN) * p) / STEP) * STEP; });
    }
    var v = Number(root.getAttribute('data-value'));
    if (isNaN(v)) v = Math.round(((MIN + MAX) / 2) / STEP) * STEP;
    v = Math.max(MIN, Math.min(MAX, Math.round(v / STEP) * STEP));
    var lastX = 0, lastT = 0, still = 0;
    function fmt(n) { return String(n) + UNIT; }
    function paint() {
      var p = (v - MIN) / (MAX - MIN);
      root.style.setProperty('--v', p.toFixed(4));
      out.textContent = fmt(v);
      thumb.setAttribute('aria-valuemin', String(MIN));
      thumb.setAttribute('aria-valuemax', String(MAX));
      thumb.setAttribute('aria-valuenow', String(v));
      thumb.setAttribute('aria-valuetext', fmt(v));
      ticks.forEach(function (t, i) { t.classList.toggle('on', marks[i] <= v); });
    }
    function notify() { if (window.__onSliderInput) window.__onSliderInput(key, v); }
    function tilt(deg) {
      if (rm) return;
      bub.style.setProperty('--tilt', Math.max(-22, Math.min(22, deg)).toFixed(1) + 'deg');
      clearTimeout(still);
      still = setTimeout(function () { bub.style.setProperty('--tilt', '0deg'); }, 90);
    }
    function snap(nv) { return Math.max(MIN, Math.min(MAX, Math.round(nv / STEP) * STEP)); }
    function fromX(x) {
      var r = track.getBoundingClientRect();
      if (!r.width) return;
      var p = Math.max(0, Math.min(1, (x - r.left) / r.width));
      var nv = snap(MIN + p * (MAX - MIN));
      if (nv === v) return;
      v = nv; paint(); notify();
    }
    track.addEventListener('pointerdown', function (e) {
      if (e.button !== 0) return;
      track.setPointerCapture(e.pointerId);
      root.classList.add('is-drag');
      lastX = e.clientX; lastT = performance.now();
      fromX(e.clientX);
      thumb.focus({ preventScroll: true });
    });
    track.addEventListener('pointermove', function (e) {
      if (!track.hasPointerCapture(e.pointerId)) return;
      var now = performance.now();
      var vel = (e.clientX - lastX) / Math.max(8, now - lastT);
      lastX = e.clientX; lastT = now;
      tilt(-vel * 14);
      fromX(e.clientX);
    });
    function end() { root.classList.remove('is-drag'); bub.style.setProperty('--tilt', '0deg'); }
    track.addEventListener('pointerup', end);
    track.addEventListener('pointercancel', end);
    thumb.addEventListener('keydown', function (e) {
      var d = { ArrowRight: STEP, ArrowUp: STEP, ArrowLeft: -STEP, ArrowDown: -STEP, PageUp: 10 * STEP, PageDown: -10 * STEP }[e.key];
      if (e.key === 'Home') d = MIN - MAX;
      if (e.key === 'End') d = MAX - MIN;
      if (!d) return;
      e.preventDefault();
      var nv = snap(v + d);
      if (nv === v) return;
      v = nv; paint();
      tilt(d > 0 ? -9 : 9);
      notify();
    });
    window.__sliders = window.__sliders || {};
    window.__sliders[key] = {
      get: function () { return v; },
      set: function (nv) { var n = snap(Number(nv)); if (n === v) return; v = n; paint(); }
    };
    paint();
  }
  window.__initSliders = function (scope) {
    var list = (scope || document).querySelectorAll('.u017');
    for (var i = 0; i < list.length; i++) init(list[i]);
  };
  window.__initSliders(document);
})();
    </script>
    <!-- Lucian UX/UI Prompt #013 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#013 -->
    <div class="ux u013" id="powerRoot">
      <button class="u013-sw" type="button" role="switch" aria-checked="false">
        <span class="u013-knob" aria-hidden="true">
          <svg viewBox="0 0 24 24"><path class="u013-x" d="M7.5 7.5l9 9M16.5 7.5l-9 9"/><path class="u013-v" d="M5.5 12.5l4.5 4.5 8.5-9"/></svg>
        </span>
      </button>
      <div class="u013-txt">
        <b class="u013-lab">灯带电源</b>
        <span class="u013-sub" aria-live="polite"><span>当前关闭 · 点按或拖动打开</span><span>当前开启 · 点按或拖动关闭</span></span>
      </div>
    </div>
    <script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var sw = root.querySelector('.u013-sw');
  var knob = root.querySelector('.u013-knob');
  var lab = root.querySelector('.u013-lab');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var id = 'u013-l-' + Math.random().toString(36).slice(2, 7);
  lab.id = id;
  sw.setAttribute('aria-labelledby', id);
  var on = false, t = 0;
  function paint(v, animate) {
    on = v;
    root.classList.toggle('is-on', v);
    sw.setAttribute('aria-checked', String(v));
    if (animate && !rm) {
      root.classList.add('is-stretch');
      clearTimeout(t);
      t = setTimeout(function () { root.classList.remove('is-stretch'); }, 170);
    }
  }
  function set(v) {
    var changed = v !== on;
    paint(v, true);
    if (changed && window.__powerNotify) window.__powerNotify(v);
  }
  var drag = null;
  sw.addEventListener('pointerdown', function (e) {
    if (e.button !== 0) return;
    drag = { x: e.clientX, moved: false, start: on ? 72 : 8 };
    sw.setPointerCapture(e.pointerId);
  });
  sw.addEventListener('pointermove', function (e) {
    if (!drag) return;
    var k = sw.getBoundingClientRect().width / sw.offsetWidth || 1;
    var dx = (e.clientX - drag.x) / k;
    if (Math.abs(dx) > 4) drag.moved = true;
    if (!drag.moved) return;
    root.classList.add('is-drag');
    var x = Math.max(8, Math.min(72, drag.start + dx));
    knob.style.left = x + 'px';
    knob.style.width = (60 + Math.min(18, Math.abs(dx) * 0.25)) + 'px';
  });
  function end(e) {
    if (!drag) return;
    var d = drag; drag = null;
    root.classList.remove('is-drag');
    var x = parseFloat(knob.style.left || (on ? 72 : 8));
    knob.style.left = ''; knob.style.width = '';
    if (d.moved) { set(x > 40); sw._skip = true; }
  }
  sw.addEventListener('pointerup', end);
  sw.addEventListener('pointercancel', end);
  sw.addEventListener('click', function () {
    if (sw._skip) { sw._skip = false; return; }
    set(!on);
  });
  window.__powerSwitch = {
    set: function (v) { paint(!!v, false); },
    get: function () { return on; }
  };
})();
    </script>
  </section>
  <section class="card">
    <div class="ch"><b>灯效</b><span class="hint">两套协议灯效编号互不相通，各列各的；速度对两种灯带都生效</span></div>
    <div class="efProto" id="mrBlock">
      <div class="eh"><span class="badge mr">MR Star</span><span id="mrCount" class="hint"></span><button class="mini" data-clear="mrstar">纯色</button></div>
      <div id="mrList" class="efGrid"></div>
    </div>
    <div class="efProto" id="elkBlock">
      <div class="eh"><span class="badge elk">ELK</span><span id="elkCount" class="hint"></span><button class="mini" data-clear="elk">纯色</button></div>
      <div id="elkList" class="efGrid"></div>
    </div>
  </section>
</main>
</div>
<!-- Lucian UX/UI Prompt #435 · MIT License (c) 2026 Seokwoooo · https://lucianlabs.dev/uxui-prompt/#435 -->
<div class="ux u435 lx-toast" id="toastRoot">
  <section class="u435-rg" aria-label="通知"></section>
</div>
<script>
(function () {
  var root = document.currentScript.previousElementSibling;
  var rg = root.querySelector('.u435-rg');
  var rm = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var T = { close: '关闭' };
  var H = 56, GAP = 8, LIFE = 3200, MAX = 3;
  var toasts = [], open = false, paused = false;

  function layout() {
    var live = toasts.filter(function (t) { return !t.gone; }), n = live.length;
    if (!n) { open = false; paused = false; rg.classList.remove('is-paused'); }
    root.classList.toggle('is-live', n > 0);
    live.forEach(function (t, k) {
      var i = n - 1 - k;
      var y = open ? -i * (H + GAP) : -i * 11, s = open ? 1 : 1 - i * 0.055;
      t.el.style.setProperty('--y', y + 'px');
      t.el.style.setProperty('--s', s.toFixed(3));
      t.el.style.setProperty('--o', i < MAX ? 1 : 0);
      t.el.style.zIndex = String(20 - i);
      t.el.classList.toggle('is-back', !open && i > 0);
    });
    rg.style.height = (open && n > 1 ? n * H + (n - 1) * GAP : H + 20) + 'px';
  }
  function timer(t) {
    clearTimeout(t.tm);
    t.t0 = Date.now();
    if (!paused) t.tm = setTimeout(function () { if (root.isConnected) dismiss(t); }, t.left);
  }
  function bar(t, ms) {
    var pb = t.el.querySelector('.u435-pb');
    pb.innerHTML = '<i style="animation-duration:' + ms + 'ms"></i>';
    t.left = ms;
    timer(t);
  }
  function make(type, text, animate) {
    var el = document.createElement('div');
    el.className = 'u435-t' + (type === 'err' ? ' is-err' : '');
    el.setAttribute('role', type === 'err' ? 'alert' : 'status');
    var icon = type === 'err'
      ? '<path d="M7 7l10 10M17 7 7 17"/>'
      : '<path d="m6 12.5 4 4 8-9"/>';
    el.innerHTML = '<span class="u435-ic" aria-hidden="true"><span class="ok"><svg viewBox="0 0 24 24">' + icon + '</svg></span><span class="bk"><svg viewBox="0 0 24 24"><path d="M9 14 4.5 9.5 9 5"/><path d="M4.5 9.5h9a5.5 5.5 0 0 1 0 11H11"/></svg></span></span>' +
      '<span class="u435-tx"><b></b><b aria-hidden="true"></b></span><button type="button" class="u435-x"><svg viewBox="0 0 24 24" aria-hidden="true"><path d="M6 6l12 12M18 6 6 18"/></svg></button><span class="u435-pb" aria-hidden="true"></span>';
    el.querySelector('.u435-tx b').textContent = text;
    el.querySelector('.u435-x').setAttribute('aria-label', T.close);
    var t = { el: el };
    el.querySelector('.u435-x').addEventListener('click', function () { dismiss(t); });
    swipe(t);
    toasts.push(t);
    if (animate && !rm) {
      el.classList.add('is-in');
      el.style.setProperty('--y', '84px'); el.style.setProperty('--s', '.9'); el.style.setProperty('--o', '0');
      el.style.transition = 'none';
      rg.appendChild(el);
      void el.offsetWidth;
      el.style.transition = '';
    } else rg.appendChild(el);
    bar(t, LIFE);
    var live = toasts.filter(function (x) { return !x.gone; });
    if (live.length > MAX) dismiss(live[0], 0, true);
    layout();
    return t;
  }
  function dismiss(t, dir, quiet) {
    if (t.gone) return;
    t.gone = true;
    clearTimeout(t.tm);
    var el = t.el;
    if (el.contains(document.activeElement)) {
      var other = toasts.filter(function (x) { return !x.gone; }).pop();
      if (other) other.el.querySelector('.u435-x').focus({ preventScroll: true });
    }
    el.style.pointerEvents = 'none';
    var done = function () { el.remove(); var i = toasts.indexOf(t); if (i >= 0) toasts.splice(i, 1); };
    layout();
    if (rm || !el.animate) { done(); return; }
    var y = el.style.getPropertyValue('--y') || '0px', s = el.style.getPropertyValue('--s') || '1';
    if (dir) {
      var v = Math.max(1.2, Math.abs(t.v || 0)), dist = 380, dur = Math.max(160, Math.min(320, dist / v));
      el.classList.add('is-drag');
      el.animate([{ transform: 'translate3d(' + (t.dx || 0) + 'px,' + y + ',0) scale(' + s + ')', opacity: 1 }, { transform: 'translate3d(' + dir * dist + 'px,' + y + ',0) scale(' + s + ') rotate(' + dir * 6 + 'deg)', opacity: 0 }], { duration: dur, easing: 'cubic-bezier(.2,.7,.3,1)', fill: 'forwards' }).onfinish = done;
    } else {
      el.animate([{ opacity: quiet ? 0 : 1 }, { transform: 'translate3d(0,calc(' + y + ' + 14px),0) scale(' + (s * 0.94) + ')', opacity: 0 }], { duration: 260, easing: 'cubic-bezier(.4,0,.6,1)', fill: 'forwards' }).onfinish = done;
    }
  }
  function swipe(t) {
    var el = t.el, on = false, x0 = 0, last = [];
    el.addEventListener('pointerdown', function (e) {
      if (e.button !== 0 || e.target.closest('button') || t.gone) return;
      on = true; x0 = e.clientX; t.dx = 0; t.v = 0; last = [[e.clientX, e.timeStamp]];
      el.classList.add('is-drag');
      try { el.setPointerCapture(e.pointerId); } catch (er) {  }
    });
    el.addEventListener('pointermove', function (e) {
      if (!on) return;
      var k = root.getBoundingClientRect().width / root.offsetWidth || 1;
      t.dx = (e.clientX - x0) / k;
      last.push([e.clientX, e.timeStamp]);
      if (last.length > 5) last.shift();
      el.style.setProperty('--x', t.dx.toFixed(1) + 'px');
      el.style.opacity = String(Math.max(0.35, 1 - Math.abs(t.dx) / 320));
    });
    var end = function () {
      if (!on) return;
      on = false;
      var a = last[0], b = last[last.length - 1], k = root.getBoundingClientRect().width / root.offsetWidth || 1;
      t.v = b && a && b[1] > a[1] ? (b[0] - a[0]) / k / (b[1] - a[1]) : 0;
      el.style.opacity = '';
      if (Math.abs(t.dx) > 80 || Math.abs(t.v) > 0.6) { dismiss(t, (Math.abs(t.v) > 0.6 ? t.v : t.dx) > 0 ? 1 : -1); return; }
      el.classList.remove('is-drag');
      el.style.setProperty('--x', '0px');
      t.dx = 0;
    };
    el.addEventListener('pointerup', end);
    el.addEventListener('pointercancel', end);
  }
  function setOpen(v) {
    if (open === v) return;
    open = v;
    paused = v;
    rg.classList.toggle('is-paused', v);
    toasts.forEach(function (t) {
      if (t.gone) return;
      if (v) { clearTimeout(t.tm); t.left = Math.max(500, t.left - (Date.now() - t.t0)); } else timer(t);
    });
    layout();
  }
  var leaveT = 0;
  rg.addEventListener('pointerenter', function () { clearTimeout(leaveT); setOpen(true); });
  rg.addEventListener('pointerleave', function () { clearTimeout(leaveT); leaveT = setTimeout(function () { if (!rg.contains(document.activeElement)) setOpen(false); }, 120); });
  rg.addEventListener('focusin', function () { setOpen(true); });
  rg.addEventListener('focusout', function (e) { if (!rg.contains(e.relatedTarget)) setOpen(false); });
  rg.addEventListener('keydown', function (e) {
    if (e.key !== 'Escape') return;
    var el = e.target.closest('.u435-t'), t = toasts.filter(function (x) { return x.el === el; })[0];
    if (t && !t.gone) { e.preventDefault(); e.stopPropagation(); dismiss(t); }
  });
  window.__dropToast = function (type, text) {
    if (!text) return;
    make(type === 'err' ? 'err' : 'ok', text, true);
  };
})();
</script>
<script>
const $ = id => document.getElementById(id);
let state = null;
const selected = new Set();
const cards = new Map();
let effectsBuilt = false;
let levelTouchedAt = 0;
let levelTimer = null;
let speedTouchedAt = 0;
let speedTimer = null;
let colorTimer = null;
let pendingColor = null;
let colorTouchedAt = 0;
let powerTouchedAt = 0;
let reconnecting = false;

function hsvToRgb(h, s, v){
  h = ((h % 360) + 360) % 360;
  const c = v * s, x = c * (1 - Math.abs((h / 60) % 2 - 1)), m = v - c;
  let r = 0, g = 0, b = 0;
  if (h < 60){ r = c; g = x; } else if (h < 120){ r = x; g = c; } else if (h < 180){ g = c; b = x; }
  else if (h < 240){ g = x; b = c; } else if (h < 300){ r = x; b = c; } else { r = c; b = x; }
  return [Math.round((r + m) * 255), Math.round((g + m) * 255), Math.round((b + m) * 255)];
}
function rgbToHsv(r, g, b){
  r /= 255; g /= 255; b /= 255;
  const max = Math.max(r, g, b), min = Math.min(r, g, b), d = max - min;
  let h = 0;
  if (d){
    if (max === r) h = ((g - b) / d) % 6;
    else if (max === g) h = (b - r) / d + 2;
    else h = (r - g) / d + 4;
    h *= 60; if (h < 0) h += 360;
  }
  return [h, max === 0 ? 0 : d / max, max];
}
function hexOf(rgb){ return '#' + (rgb >>> 0).toString(16).padStart(6, '0').slice(-6); }
function rgbOfHex(h){ return parseInt(String(h).replace('#', ''), 16) || 0; }

function showMsg(t, err){
  if (window.__dropToast) window.__dropToast(err ? 'err' : 'ok', t);
}
function errText(out){
  const errs = ((out && out.results) || []).filter(r => !r.ok).map(r => r.name + '：' + r.error);
  return (out && out.error) || errs.join('；') || '操作失败';
}
async function control(body, opts){
  opts = opts || {};
  try {
    const res = await fetch('/api/led/control', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)});
    const out = await res.json().catch(() => ({ok: false, error: 'HTTP ' + res.status}));
    if (out.state) applyState(out.state);
    if (!res.ok || out.ok === false){
      if (!opts.quiet) showMsg(errText(out), true);
      return out;
    }
    if (!opts.quiet) showMsg('已发送');
    return out;
  } catch (e){
    if (!opts.quiet) showMsg('连不上灯带服务', true);
    return {ok: false, error: e.message};
  }
}

function queueColor(rgb){
  pendingColor = rgb;
  if (colorTimer) return;
  colorTimer = setTimeout(() => {
    colorTimer = null;
    const t = Array.from(selected);
    if (!t.length || pendingColor == null) return;
    const rgbNow = pendingColor; pendingColor = null;
    control({op: 'setColor', targets: t, rgb: rgbNow}, {quiet: true}).then(out => {
      if (out && out.ok === false) showMsg(errText(out), true);
    });
  }, 130);
}

const PRESETS = [
  ['暖白', '#ffd9a8'], ['冷白', '#eaf2ff'], ['烛光', '#ff9a4d'], ['珊瑚', '#ff5e6c'],
  ['玫瑰', '#ff4d8d'], ['紫罗兰', '#a259ff'], ['深夜蓝', '#3d6bff'], ['湖蓝', '#23b5d3'],
  ['薄荷', '#2fe6a7'], ['森林绿', '#3ddc84']
];
function buildPresets(){
  $('presets').replaceChildren(...PRESETS.map(([name, hex]) => {
    const b = document.createElement('button');
    b.type = 'button';
    b.className = 'pre';
    b.dataset.hex = hex;
    b.style.setProperty('--u479-s', hex);
    b.title = name + ' ' + hex;
    b.setAttribute('aria-label', name + ' ' + hex);
    b.setAttribute('aria-pressed', 'false');
    b.onclick = () => {
      if (!selected.size) return showMsg('请先选择灯带', true);
      const rgb = rgbOfHex(hex);
      if (window.__picker) window.__picker.setHex(hex, true);
      $('hexNow').textContent = hex;
      colorTouchedAt = Date.now();
      $('presets').querySelectorAll('.pre').forEach(x => x.setAttribute('aria-pressed', String(x === b)));
      control({op: 'setColor', targets: Array.from(selected), rgb});
    };
    return b;
  }));
}

function buildStrips(){
  const host = $('strips');
  cards.clear();
  const els = state.strips.map(s => {
    const root = document.createElement('div');
    root.className = 'strip';
    root.innerHTML = '<button type="button" class="u433-cb lx-cb" role="checkbox" aria-checked="false" aria-label="选择"><svg viewBox="0 0 24 24" aria-hidden="true"><path class="u433-chk" d="m5.5 12.5 4 4 9-9.5"/><path class="u433-dash" d="M6.5 12h11"/></svg></button><div class="nm"></div><div class="pr"></div><div class="st"><i class="dot"></i><span class="txt"></span></div><div class="sw"></div><div class="ef"></div>';
    root.querySelector('.nm').textContent = s.name;
    const pr = root.querySelector('.pr');
    pr.textContent = s.protoLabel;
    pr.className = 'pr ' + (s.proto === 'elk' ? 'elk' : 'mr');
    const cb = root.querySelector('.lx-cb');
    cb.setAttribute('aria-label', '选择 ' + s.name);
    const toggle = e => {
      if (e && e.stopPropagation) e.stopPropagation();
      if (selected.has(s.index)) selected.delete(s.index); else selected.add(s.index);
      render();
    };
    cb.addEventListener('click', toggle);
    root.onclick = toggle;
    cards.set(s.index, root);
    return root;
  });
  host.replaceChildren(...els);
}

function buildEffects(){
  if (effectsBuilt || !state) return;
  const mr = state.effects.mrstar || [], elk = state.effects.elk || [];
  if (!mr.length && !elk.length) return;
  effectsBuilt = true;
  const fill = (proto, list, host, countId) => {
    $(countId).textContent = list.length + ' 项';
    host.replaceChildren(...list.map(e => {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = 'u019-chip ef';
      b.dataset.proto = proto; b.dataset.id = String(e.id);
      b.setAttribute('aria-pressed', 'false');
      b.innerHTML = '<i aria-hidden="true"><svg viewBox="0 0 16 16"><path d="M3.5 8.4l3 3 6-6.4"/></svg></i><span></span>';
      b.querySelector('span').textContent = e.cn;
      b.title = e.name + '（id ' + e.id + '）';
      b.onclick = () => applyEffect(proto, e.id);
      return b;
    }));
  };
  fill('mrstar', mr, $('mrList'), 'mrCount');
  fill('elk', elk, $('elkList'), 'elkCount');
}

async function applyEffect(proto, id){
  if (!state) return;
  const targets = state.strips.filter(s => s.proto === proto && selected.has(s.index));
  if (!targets.length){
    showMsg('请先选中 ' + (proto === 'mrstar' ? 'MR Star' : 'ELK') + ' 灯带', true);
    return;
  }
  let lastErr = null;
  const speed = window.__sliders && window.__sliders.speed ? window.__sliders.speed.get() : 60;
  for (const s of targets){
    const out = await control({op: 'setEffect', target: s.index, effect: id, speed}, {quiet: true});
    if (out && out.ok === false){ lastErr = errText(out); break; }
  }
  if (lastErr) showMsg(lastErr, true);
  else showMsg(id == null ? '已取消灯效' : '已切换灯效');
}

const reBtnEl = document.getElementById('reBtn');
const reLblEl = reBtnEl ? reBtnEl.querySelector('.u438-l') : null;
let reFull = 0;
function reMeasure(){
  if (!reBtnEl || !reLblEl) return;
  if (reBtnEl.dataset.s !== 'idle') return;
  reBtnEl.style.setProperty('--w', 'auto');
  const w = reLblEl.getBoundingClientRect().width;
  if (!w) return;
  reFull = Math.ceil(w) + 24;
  reBtnEl.style.setProperty('--w', reFull + 'px');
}

function render(){
  if (!state) return;
  const mEl = document.querySelector('main');
  if (mEl) document.documentElement.style.setProperty('--sbw', Math.max(0, mEl.offsetWidth - mEl.clientWidth) + 'px');
  const strips = state.strips || [];
  const b = state.bridge || {};
  const online = strips.filter(s => s.connected).length;
  const scanBusy = reconnecting || Boolean(state.scan && state.scan.scanning);
  $('stat').textContent = scanBusy
    ? (reconnecting ? '正在重连灯带…' : '正在扫描灯带…')
    : '蓝牙桥' + (b.running ? '运行中' : '未运行') + ' · ' + online + '/' + strips.length + ' 在线';
  const rb = $('reBtn');
  rb.disabled = scanBusy || rb.dataset.s === 'ok';
  if (scanBusy){
    if (rb.dataset.s !== 'busy'){ rb.dataset.s = 'busy'; rb.style.setProperty('--w', '30px'); }
    $('reLive').textContent = reconnecting ? '正在重连灯带' : '正在扫描灯带';
  } else if (rb.dataset.s === 'busy'){
    rb.dataset.s = 'idle';
    reMeasure();
    $('reLive').textContent = '';
  }
  for (const s of strips){
    const el = cards.get(s.index); if (!el) continue;
    const on = selected.has(s.index);
    el.classList.toggle('on', on);
    const cb = el.querySelector('.lx-cb');
    if (cb) cb.setAttribute('aria-checked', String(on));
    el.querySelector('.dot').className = 'dot' + (s.connected ? ' ok' : '');
    el.querySelector('.txt').textContent = s.connected ? '在线' : (s.lastError ? '离线' : '未连接');
    el.querySelector('.sw').style.background = s.target.hex;
    el.querySelector('.ef').textContent = s.target.effectId != null ? s.target.effectLabel : '纯色';
    el.title = s.lastError ? s.lastError : s.address;
  }
  const selCount = strips.filter(s => selected.has(s.index)).length;
  const ab = $('allBtn');
  if (ab) ab.setAttribute('aria-checked', selCount === 0 ? 'false' : (selCount === strips.length ? 'true' : 'mixed'));
  const mrSel = strips.filter(s => s.proto === 'mrstar' && selected.has(s.index)).length;
  const elkSel = strips.filter(s => s.proto === 'elk' && selected.has(s.index)).length;
  $('mrBlock').classList.toggle('dim', mrSel === 0);
  $('elkBlock').classList.toggle('dim', elkSel === 0);
  document.querySelectorAll('.ef').forEach(btn => {
    const proto = btn.dataset.proto, id = Number(btn.dataset.id);
    const hit = strips.some(s => s.proto === proto && selected.has(s.index) && s.target.effectId === id);
    btn.setAttribute('aria-pressed', String(hit));
  });
  const first = strips.find(s => selected.has(s.index)) || strips[0];
  const curHex = first && first.target ? String(first.target.hex || '').toLowerCase() : '';
  document.querySelectorAll('#presets .pre').forEach(b2 => b2.setAttribute('aria-pressed', String(!!curHex && b2.dataset.hex === curHex)));
  // 用户正在拖动/输入颜色时不要被轮询覆盖；静默同步也不会反过来再发一次 setColor
  if (first && !(window.__picker && window.__picker.isActive()) && Date.now() - colorTouchedAt > 1500){
    $('hexNow').textContent = first.target.hex;
    if (window.__picker) window.__picker.setHex(first.target.hex, true);
  }
  if (first && Date.now() - levelTouchedAt > 1500 && window.__sliders && window.__sliders.level){
    const lv = Math.max(1, Math.round(first.target.level * 100));
    window.__sliders.level.set(lv);
  }
  if (first && Date.now() - speedTouchedAt > 1500 && first.target.speed != null && window.__sliders && window.__sliders.speed){
    const sp = Math.max(1, Math.round(first.target.speed));
    window.__sliders.speed.set(sp);
  }
  if (Date.now() - powerTouchedAt > 1500) syncPower();
}

function selectedOn(){
  if (!state) return false;
  const sel = state.strips.filter(s => selected.has(s.index));
  return sel.length > 0 && sel.every(s => s.target && s.target.on);
}
function syncPower(){
  if (window.__powerSwitch) window.__powerSwitch.set(selectedOn());
}
window.__powerNotify = function(v){
  if (!selected.size){ showMsg('请先选择灯带', true); syncPower(); return; }
  powerTouchedAt = Date.now();
  control({op: 'setPower', targets: Array.from(selected), on: v}).then(out => {
    if (!out || out.ok === false) syncPower();
  });
};
window.__onPick = function(rgb, hexUpper){
  const packed = ((rgb[0] << 16) | (rgb[1] << 8) | rgb[2]) >>> 0;
  $('hexNow').textContent = hexOf(packed);
  colorTouchedAt = Date.now();
  queueColor(packed);
};
window.__onSliderInput = function(key, v){
  if (key === 'level'){
    levelTouchedAt = Date.now();
    if (levelTimer) clearTimeout(levelTimer);
    levelTimer = setTimeout(() => {
      levelTimer = null;
      const t = Array.from(selected);
      if (!t.length) return;
      control({op: 'setBrightness', targets: t, level: v / 100}, {quiet: true}).then(out => {
        if (out && out.ok === false) showMsg(errText(out), true);
      });
    }, 130);
  } else if (key === 'speed'){
    speedTouchedAt = Date.now();
    if (speedTimer) clearTimeout(speedTimer);
    speedTimer = setTimeout(() => {
      speedTimer = null;
      const t = Array.from(selected);
      if (!t.length) return;
      control({op: 'setSpeed', targets: t, speed: v}, {quiet: true}).then(out => {
        if (out && out.ok === false) showMsg(errText(out), true);
      });
    }, 130);
  }
};

function applyState(s){
  if (!s || !Array.isArray(s.strips)) return;
  const firstLoad = !state;
  state = s;
  if (firstLoad){
    s.strips.forEach(x => selected.add(x.index));
    buildStrips();
  } else if (cards.size !== s.strips.length){
    buildStrips();
  }
  buildEffects();
  render();
}

$('allBtn').onclick = () => {
  if (!state) return;
  const all = state.strips.every(s => selected.has(s.index));
  selected.clear();
  if (!all) state.strips.forEach(s => selected.add(s.index));
  render();
};
$('reBtn').onclick = async () => {
  if (reconnecting) return;
  reconnecting = true;
  render();
  $('reLive').textContent = '正在重连灯带';
  let doneOk = false;
  try {
    const res = await fetch('/api/led/control', {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({op: 'refresh'})});
    const out = await res.json().catch(() => ({ok: false, error: 'HTTP ' + res.status}));
    if (out.state) applyState(out.state);
    if (out.error){
      showMsg(out.error, true);
    } else if (out.changes && out.changes.length){
      doneOk = true;
      showMsg('已更新 ' + out.changes.length + ' 条灯带地址并重连');
    } else if (out.ok){
      doneOk = true;
      showMsg(out.scanned ? '扫描完成，灯带已全部在线' : '已重连');
    } else {
      showMsg(errText(out), true);
    }
  } catch (e){
    showMsg('连不上灯带服务', true);
  } finally {
    reconnecting = false;
    const scanning = !!(state && state.scan && state.scan.scanning);
    if (doneOk && !scanning){
      const rb = $('reBtn');
      rb.dataset.s = 'ok';
      rb.style.setProperty('--w', '30px');
      rb.disabled = true;
      $('reLive').textContent = '已重连';
      render();
      setTimeout(() => {
        if (reconnecting || (state && state.scan && state.scan.scanning)) { render(); return; }
        rb.dataset.s = 'idle';
        rb.disabled = false;
        rb.style.setProperty('--w', 'auto');
        reMeasure();
        $('reLive').textContent = '';
      }, 800);
    } else {
      render();
    }
  }
};
document.querySelectorAll('[data-clear]').forEach(b => {
  b.onclick = () => applyEffect(b.dataset.clear, null);
});

const offCard = $('offCard');
const offMain = document.querySelector('main');
let offShown = false, offCountTimer = null, offLeft = 0;
function offParts(){
  return {
    pill: offCard.querySelector('.u090-pill'),
    cd: offCard.querySelector('.u090-cd'),
    label: offCard.querySelector('.u090-go span'),
    go: offCard.querySelector('.u090-go'),
    ring: offCard.querySelector('.u090-ring circle+circle'),
    dots: offCard.querySelectorAll('.u090-dots i')
  };
}
function offNeed(s){ return !s || ((!s.strips || !s.strips.length) && s.bridge && s.bridge.running === false); }
function offStop(){ if (offCountTimer){ clearInterval(offCountTimer); offCountTimer = null; } }
function offCountdown(sec){
  offStop();
  const p = offParts();
  p.ring.style.transition = 'none'; p.ring.style.strokeDashoffset = 0; void p.ring.getBoundingClientRect();
  p.ring.style.transition = 'stroke-dashoffset ' + sec + 's linear'; p.ring.style.strokeDashoffset = 100;
  offLeft = sec;
  function tick(){
    if (!offShown) return;
    p.cd.textContent = '自动重试 ' + offLeft + ' 秒后';
    if (offLeft <= 0){ offStop(); offAttempt(); return; }
    offLeft--;
  }
  tick();
  offCountTimer = setInterval(tick, 1000);
}
function showOffCard(){
  if (!offCard || offShown) return;
  offShown = true;
  offCard.hidden = false;
  if (offMain) offMain.classList.add('off');
  offCard.dataset.s = 'wait';
  const p = offParts();
  p.pill.textContent = '未运行'; p.pill.style.setProperty('--c', 'var(--ux-danger)');
  p.label.textContent = '立即重试';
  p.go.removeAttribute('aria-disabled');
  p.cd.textContent = '';
  p.dots.forEach((d, i) => { d.className = i === 0 ? 'f' : ''; });
  offCard.classList.remove('zap');
  $('stat').textContent = '';
  offCountdown(5);
}
function hideOffCard(){
  if (!offCard || !offShown) return;
  offShown = false;
  offStop();
  offCard.hidden = true;
  if (offMain) offMain.classList.remove('off');
  offCard.classList.remove('zap');
}
async function offAttempt(){
  if (!offCard || !offShown) return;
  offStop();
  offCard.dataset.s = 'try';
  const p = offParts();
  p.pill.textContent = '连接中'; p.pill.style.setProperty('--c', 'var(--ux-warn)');
  p.label.textContent = '连接中';
  p.go.setAttribute('aria-disabled', 'true');
  p.cd.textContent = '正在尝试连接灯带服务…';
  const ok = await poll();
  if (!ok && offShown){
    offCard.dataset.s = 'wait';
    p.pill.textContent = '未运行'; p.pill.style.setProperty('--c', 'var(--ux-danger)');
    p.label.textContent = '立即重试';
    p.go.removeAttribute('aria-disabled');
    offCountdown(5);
  }
}
if (offCard){
  offCard.querySelector('.u090-go').onclick = () => {
    if (offCard.dataset.s === 'try') return;
    offAttempt();
  };
}

async function poll(){
  try {
    const res = await fetch('/api/led/state', {cache: 'no-store'});
    const s = await res.json().catch(() => null);
    if (!res.ok || !s || s.ok === false) throw new Error((s && s.error) || ('HTTP ' + res.status));
    applyState(s);
    if (offNeed(s)) { if (!offShown) showOffCard(); }
    else hideOffCard();
    return true;
  } catch (e){
    if (offNeed(state)) { if (!offShown) showOffCard(); }
    return false;
  }
}
buildPresets();
reMeasure();
if (document.fonts && document.fonts.ready) document.fonts.ready.then(() => { if (reBtnEl) reMeasure(); });
poll();
setInterval(poll, 1000);
</script>
</body></html>`

var tpl = template.Must(template.New("p").Parse(pageHTML))

func main() {
	addr := flag.String("addr", ":8088", "监听地址")
	dir := flag.String("dir", "/var/drop", "存储目录")
	days := flag.Int("days", 7, "保留天数，0 表示不清理")
	flag.Parse()

	// 限制 Go 堆在 64 MB 以内：上传下载都是流式转发，用不了多少内存，
	// 把余量留给同机的 Node、蓝牙桥和浏览器。
	debug.SetMemoryLimit(64 << 20)

	st, err := NewStore(*dir)
	if err != nil {
		log.Fatalf("无法初始化存储目录 %s: %v", *dir, err)
	}
	log.Printf("存储目录: %s，监听 %s", *dir, *addr)
	loadBG(*dir)

	// -days 0 表示永不清理：连清理协程都不用起，省得每小时空转
	if *days > 0 {
		go func() {
			for {
				if n := st.Cleanup(time.Duration(*days) * 24 * time.Hour); n > 0 {
					log.Printf("自动清理 %d 个过期条目", n)
				}
				time.Sleep(time.Hour)
			}
		}()
	} else {
		log.Printf("自动清理已关闭（-days 0），条目会一直保留直到手动删除")
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 页面会被缓存的话，改版后手机还会拿旧页面（旧按钮指向已删的路由）
		w.Header().Set("Cache-Control", "no-store")
		tpl.Execute(w, nil)
	})

	// 灯带控制页
	ledPage := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/led" && r.URL.Path != "/led/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		io.WriteString(w, ledPageHTML)
	}
	http.HandleFunc("/led", ledPage)
	http.HandleFunc("/led/", ledPage)

	// /api/led/* 转发给本机灯带服务（Node，127.0.0.1:18089）
	const ledBase = "http://127.0.0.1:18089"
	// 重连+扫描实测最长 20 秒出头，留点余量；灯带服务卡死时也要能报错而不是一直转圈
	ledClient := &http.Client{Timeout: 45 * time.Second}
	http.HandleFunc("/api/led/", func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		if r.Method == "POST" {
			body, _ = io.ReadAll(io.LimitReader(r.Body, 64<<10))
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, ledBase+r.URL.Path, bytes.NewReader(body))
		if err != nil {
			replyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "灯带服务未运行"})
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := ledClient.Do(req)
		if err != nil {
			replyJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "灯带服务未运行"})
			return
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})

	http.HandleFunc("/api/items", func(w http.ResponseWriter, r *http.Request) {
		items := st.List()
		var used int64
		for _, it := range items {
			used += it.Size
		}
		// 设备没有可靠的时钟（未注册时停在 1981 年），所以下发「距今多少秒」，
		// 由浏览器换算成相对时间，避免显示错误的绝对时间。
		now := time.Now().Unix()
		type outItem struct {
			Item
			Age int64 `json:"age"`
		}
		outs := make([]outItem, len(items))
		for i, it := range items {
			outs[i] = outItem{Item: it, Age: now - it.Time}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		json.NewEncoder(w).Encode(map[string]any{
			"items": outs,
			"used":  humanSize(used),
			"free":  humanSize(int64(diskFree(*dir))),
			"days":  *days,
			"bg":    getBG(),
		})
	})

	http.HandleFunc("/api/bg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == "POST" {
			if crossSite(r) {
				http.Error(w, `{"error":"forbidden"}`, 403)
				return
			}
			var s bgSettings
			if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&s); err != nil {
				http.Error(w, `{"error":"bad json"}`, 400)
				return
			}
			s = sanitizeBG(s)
			if s.Type == "item" {
				if _, ok := st.Get(s.Value); !ok {
					s = defaultBG()
				}
			}
			setBG(*dir, s)
			json.NewEncoder(w).Encode(s)
			return
		}
		json.NewEncoder(w).Encode(getBG())
	})

	http.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Redirect(w, r, "/", 303)
			return
		}
		if crossSite(r) {
			http.Error(w, "禁止跨站提交", 403)
			return
		}
		// 不限制上传大小，只受磁盘剩余空间约束
		// 不用 ParseMultipartForm：它会把超过内存阈值的文件落到 os.TempDir()，
		// 大视频先写一遍临时文件再挪过来，慢且多占一份磁盘。
		// 直接流式读 multipart：内存只占一个 32 KB 缓冲，不碰临时目录。
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "上传失败: "+err.Error(), 400)
			return
		}
		uid, dev := "", ""
		// 文件分片可能排在 uid/dev 前面（页面和 MCP 都是先 append 文件），
		// 所以先记下写好的文件，等整个表单读完再入库，设备信息才不会丢
		type pendingFile struct {
			id, name string
			size     int64
		}
		var pending []pendingFile
		cleanup := func() {
			for _, f := range pending {
				os.Remove(filepath.Join(*dir, f.id))
			}
		}
		for {
			part, perr := mr.NextPart()
			if perr == io.EOF {
				break
			}
			if perr != nil {
				cleanup()
				http.Error(w, "上传失败: "+perr.Error(), 400)
				return
			}
			if part.FileName() == "" {
				b, _ := io.ReadAll(io.LimitReader(part, 4096))
				switch part.FormName() {
				case "uid":
					uid = cleanUID(string(b))
				case "dev":
					dev = cleanLabel(string(b))
				}
				part.Close()
				continue
			}
			name := part.FileName()
			// 磁盘写满后其他程序也会跟着出问题，先看余量再收文件
			if free := diskFree(*dir); free < 32<<20 {
				part.Close()
				cleanup()
				http.Error(w, "空间不足：可用只剩 "+humanSize(int64(free)), 507)
				return
			}
			id := randHex(8)
			p := filepath.Join(*dir, id)
			dst, oerr := os.Create(p)
			if oerr != nil {
				part.Close()
				cleanup()
				http.Error(w, "创建文件失败: "+oerr.Error(), 500)
				return
			}
			n, cerr := io.Copy(dst, part)
			dst.Close()
			part.Close()
			if cerr != nil {
				os.Remove(p)
				cleanup()
				http.Error(w, "上传中断: "+cerr.Error(), 500)
				return
			}
			if n == 0 {
				os.Remove(p)
				continue
			}
			pending = append(pending, pendingFile{id: id, name: name, size: n})
		}
		if len(pending) == 0 {
			http.Error(w, "没有收到文件", 400)
			return
		}
		for _, f := range pending {
			st.Add(f.id, f.name, f.size, "file", "", uid, dev, "")
			log.Printf("文件 %s (%s)", f.name, humanSize(f.size))
		}
		http.Redirect(w, r, "/", 303)
	})

	http.HandleFunc("/text", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Redirect(w, r, "/", 303)
			return
		}
		if crossSite(r) {
			http.Error(w, "禁止跨站提交", 403)
			return
		}
		r.ParseForm()
		txt := strings.TrimSpace(r.FormValue("text"))
		uid := cleanUID(r.FormValue("uid"))
		dev := cleanLabel(r.FormValue("dev"))
		cid := cleanUID(r.FormValue("cid"))
		if txt != "" {
			if _, ok := st.GetByCID(cid); ok {
				http.Redirect(w, r, "/", 303)
				return
			}
			id := randHex(8)
			// 先写正文文件，成功后再入库：反过来的话磁盘满时会留下一条打不开的幽灵消息
			if err := os.WriteFile(filepath.Join(*dir, id), []byte(txt), 0644); err != nil {
				http.Error(w, "保存失败: "+err.Error(), 500)
				return
			}
			it := st.Add(id, "文字-"+time.Now().Format("150405")+".txt", int64(len(txt)), "text", txt, uid, dev, cid)
			if it.ID != id {
				// 并发重试时另一条请求已经先入库，删掉本次多写的正文文件
				os.Remove(filepath.Join(*dir, id))
			} else {
				log.Printf("文字 %d 字节", len(txt))
			}
		}
		http.Redirect(w, r, "/", 303)
	})

	// /f/ 强制下载，/v/ 内联查看（背景图、视频、缩略图都走这里）。
	// 内联那条必须用 ServeContent 才能拿到 Range/206，否则 Safari 上视频根本出不来。
	serveItem := func(prefix string, inline bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			it, ok := st.Get(strings.TrimPrefix(r.URL.Path, prefix))
			if !ok {
				http.NotFound(w, r)
				return
			}
			f, err := os.Open(filepath.Join(*dir, it.ID))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			defer f.Close()
			w.Header().Set("Cache-Control", "public, max-age=604800")
			if !inline {
				w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlEscape(it.Name))
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("Content-Length", strconv.FormatInt(it.Size, 10))
				io.Copy(w, f)
				return
			}
			w.Header().Set("Content-Type", inlineMime(it.Name))
			w.Header().Set("Content-Disposition", "inline")
			// 上传的 SVG 直接打开时脚本会在本站执行，用 CSP 把脚本关掉
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
			http.ServeContent(w, r, it.Name, time.Unix(it.Time, 0), f)
		}
	}
	http.HandleFunc("/f/", serveItem("/f/", false))
	http.HandleFunc("/v/", serveItem("/v/", true))

	http.HandleFunc("/del/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Redirect(w, r, "/", 303)
			return
		}
		if crossSite(r) {
			http.Error(w, "禁止跨站提交", 403)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/del/")
		st.Del(id)
		// 删掉的正好是背景，就回到默认，别让所有设备都白屏
		if cur := getBG(); cur.Type == "item" && cur.Value == id {
			setBG(*dir, defaultBG())
		}
		http.Redirect(w, r, "/", 303)
	})

	if err := http.ListenAndServe(*addr, nil); err != nil {
		log.Fatal(err)
	}
}

// crossSite 判断 POST 是否来自别的网站：浏览器里任何页面都能往局域网地址发跨站表单，
// 写接口要挡掉。没有 Sec-Fetch-Site / Origin 的请求（curl、MCP、脚本）放行。
func crossSite(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" {
		return sfs == "cross-site" || sfs == "same-site"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	if i := strings.Index(origin, "://"); i >= 0 {
		origin = origin[i+3:]
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh // 经 pc-drop-proxy 转发时 Host 已被改写，原始 Host 在这里
	}
	return origin != host
}

// cleanUID 只保留设备标识里的安全字符，长度限制在 64 以内
func cleanUID(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < 64; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func urlEscape(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// cleanLabel 清洗设备名：去掉控制字符，最多 40 个字符
func cleanLabel(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		n++
		if n >= 40 {
			break
		}
	}
	return b.String()
}

// 带状态码的 JSON 回复
func replyJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
