// Package secrets 는 비밀 백엔드 추상화다 (FR-PLT-SEC-01): SecretStore{Get, Put, Delete, List, Rotate}.
// 구현체: file:// (로컬 — 0600 파일, 버전 보존) · bao:// (OpenBao/Vault 호환 KV v2 HTTP API).
// 값은 로그·오류 메시지·응답 목록에 절대 싣지 않는다.
package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("secret not found")
	ErrBadPath  = errors.New("invalid secret path")
)

// Meta 는 값 없는 메타데이터다(목록·감사용).
type Meta struct {
	Path      string    `json:"path"`
	Version   int       `json:"version"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type Secret struct {
	Meta
	Value string `json:"-"`
}

type Store interface {
	Get(ctx context.Context, path string) (Secret, error)
	Put(ctx context.Context, path, value string) (Meta, error)
	Delete(ctx context.Context, path string) error
	List(ctx context.Context, prefix string) ([]Meta, error)
	// Rotate 는 새 값을 새 버전으로 쓰고 직전 버전 메타를 돌려준다(이전 값 보존 — 유예 기간 동안 롤백 가능).
	Rotate(ctx context.Context, path, value string) (prev Meta, cur Meta, err error)
	Kind() string
}

var pathRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*){0,6}$`)

func check(p string) error {
	if !pathRe.MatchString(p) {
		return fmt.Errorf("%w: %q (소문자·숫자·._- 세그먼트, '/' 구분)", ErrBadPath, p)
	}
	return nil
}

// Open 은 URI 로 저장소를 연다: file:///app/secrets · bao://openbao:8200/atlas (토큰은 token / token_file 쿼리 또는 BAO_TOKEN env).
func Open(uri string) (Store, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "file":
		dir := u.Path
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
		return &FileStore{Dir: dir}, nil
	case "bao", "baos":
		scheme := "http"
		if u.Scheme == "baos" {
			scheme = "https"
		}
		tok := u.Query().Get("token")
		if f := u.Query().Get("token_file"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("bao token_file: %w", err)
			}
			tok = strings.TrimSpace(string(b))
		}
		if tok == "" {
			tok = os.Getenv("BAO_TOKEN")
		}
		mount := strings.Trim(u.Path, "/")
		if mount == "" {
			mount = "atlas"
		}
		return &BaoStore{Addr: scheme + "://" + u.Host, Mount: mount, Token: tok, Client: &http.Client{Timeout: 5 * time.Second}}, nil
	}
	return nil, fmt.Errorf("지원하지 않는 비밀 저장소 %q (file:// · bao://)", u.Scheme)
}

// ---- file:// ----

// FileStore 는 경로마다 디렉터리, 버전마다 파일(v{n}, 0600)을 둔다. 로컬 개발·단일 노드용.
type FileStore struct {
	Dir string
	mu  sync.Mutex
}

func (f *FileStore) Kind() string { return "file" }

func (f *FileStore) versions(p string) ([]int, error) {
	ents, err := os.ReadDir(filepath.Join(f.Dir, p))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var vs []int
	for _, e := range ents {
		if n, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "v")); err == nil && strings.HasPrefix(e.Name(), "v") {
			vs = append(vs, n)
		}
	}
	sort.Ints(vs)
	return vs, nil
}

func (f *FileStore) Get(_ context.Context, p string) (Secret, error) {
	if err := check(p); err != nil {
		return Secret{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	vs, err := f.versions(p)
	if err != nil || len(vs) == 0 || fileExists(filepath.Join(f.Dir, p, "deleted")) {
		return Secret{}, ErrNotFound
	}
	v := vs[len(vs)-1]
	fp := filepath.Join(f.Dir, p, fmt.Sprintf("v%d", v))
	b, err := os.ReadFile(fp)
	if err != nil {
		return Secret{}, err
	}
	st, _ := os.Stat(fp)
	return Secret{Meta: Meta{Path: p, Version: v, UpdatedAt: st.ModTime().UTC()}, Value: string(b)}, nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (f *FileStore) Put(_ context.Context, p, value string) (Meta, error) {
	if err := check(p); err != nil {
		return Meta{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := filepath.Join(f.Dir, p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Meta{}, err
	}
	_ = os.Remove(filepath.Join(dir, "deleted"))
	vs, _ := f.versions(p)
	v := 1
	if len(vs) > 0 {
		v = vs[len(vs)-1] + 1
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".v%d.tmp", v))
	if err := os.WriteFile(tmp, []byte(value), 0o600); err != nil {
		return Meta{}, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, fmt.Sprintf("v%d", v))); err != nil {
		return Meta{}, err
	}
	return Meta{Path: p, Version: v, UpdatedAt: time.Now().UTC()}, nil
}

func (f *FileStore) Delete(_ context.Context, p string) error {
	if err := check(p); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if vs, _ := f.versions(p); len(vs) == 0 {
		return ErrNotFound
	}
	return os.WriteFile(filepath.Join(f.Dir, p, "deleted"), nil, 0o600) // 소프트 삭제(버전 보존, KV v2 와 같은 의미)
}

func (f *FileStore) List(ctx context.Context, prefix string) ([]Meta, error) {
	var out []Meta
	root := filepath.Join(f.Dir, prefix)
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() || path == root && prefix == "" {
			return nil
		}
		rel, _ := filepath.Rel(f.Dir, path)
		if check(filepath.ToSlash(rel)) != nil {
			return nil
		}
		if s, err := f.Get(ctx, filepath.ToSlash(rel)); err == nil {
			out = append(out, s.Meta)
		}
		return nil
	})
	return out, nil
}

func (f *FileStore) Rotate(ctx context.Context, p, value string) (Meta, Meta, error) {
	prev, _ := f.Get(ctx, p)
	cur, err := f.Put(ctx, p, value)
	return prev.Meta, cur, err
}

// ---- bao:// (OpenBao · Vault KV v2) ----

type BaoStore struct {
	Addr, Mount, Token string
	Client             *http.Client
}

func (b *BaoStore) Kind() string { return "bao" }

func (b *BaoStore) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	var r io.Reader
	if body != nil {
		buf, _ := json.Marshal(body)
		r = bytes.NewReader(buf)
	}
	req, _ := http.NewRequestWithContext(ctx, method, b.Addr+"/v1/"+path, r)
	req.Header.Set("X-Vault-Token", b.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := b.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode == http.StatusNotFound {
		return 404, ErrNotFound
	}
	if res.StatusCode >= 300 {
		// 응답 본문에는 값이 없지만 혹시 몰라 앞부분만
		return res.StatusCode, fmt.Errorf("openbao %s %s: %d %s", method, path, res.StatusCode, raw[:min(len(raw), 200)])
	}
	if out != nil && len(raw) > 0 {
		return res.StatusCode, json.Unmarshal(raw, out)
	}
	return res.StatusCode, nil
}

func (b *BaoStore) Get(ctx context.Context, p string) (Secret, error) {
	if err := check(p); err != nil {
		return Secret{}, err
	}
	var out struct {
		Data struct {
			Data     map[string]string `json:"data"`
			Metadata struct {
				Version     int       `json:"version"`
				CreatedTime time.Time `json:"created_time"`
			} `json:"metadata"`
		} `json:"data"`
	}
	if _, err := b.do(ctx, http.MethodGet, b.Mount+"/data/"+p, nil, &out); err != nil {
		return Secret{}, err
	}
	if out.Data.Data == nil { // 삭제된 최신 버전
		return Secret{}, ErrNotFound
	}
	return Secret{Meta: Meta{Path: p, Version: out.Data.Metadata.Version, UpdatedAt: out.Data.Metadata.CreatedTime}, Value: out.Data.Data["value"]}, nil
}

func (b *BaoStore) Put(ctx context.Context, p, value string) (Meta, error) {
	if err := check(p); err != nil {
		return Meta{}, err
	}
	var out struct {
		Data struct {
			Version     int       `json:"version"`
			CreatedTime time.Time `json:"created_time"`
		} `json:"data"`
	}
	if _, err := b.do(ctx, http.MethodPost, b.Mount+"/data/"+p, map[string]any{"data": map[string]string{"value": value}}, &out); err != nil {
		return Meta{}, err
	}
	return Meta{Path: p, Version: out.Data.Version, UpdatedAt: out.Data.CreatedTime}, nil
}

func (b *BaoStore) Delete(ctx context.Context, p string) error {
	if err := check(p); err != nil {
		return err
	}
	_, err := b.do(ctx, http.MethodDelete, b.Mount+"/data/"+p, nil, nil) // 최신 버전 소프트 삭제
	return err
}

func (b *BaoStore) List(ctx context.Context, prefix string) ([]Meta, error) {
	var out []Meta
	var walk func(string) error
	walk = func(dir string) error {
		var res struct {
			Data struct{ Keys []string } `json:"data"`
		}
		_, err := b.do(ctx, "LIST", b.Mount+"/metadata/"+dir, nil, &res)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, k := range res.Data.Keys {
			full := strings.TrimPrefix(dir+k, "/")
			if strings.HasSuffix(k, "/") {
				if err := walk(full); err != nil {
					return err
				}
				continue
			}
			if s, err := b.Get(ctx, full); err == nil {
				out = append(out, s.Meta)
			}
		}
		return nil
	}
	p := strings.Trim(prefix, "/")
	if p != "" {
		p += "/"
	}
	return out, walk(p)
}

func (b *BaoStore) Rotate(ctx context.Context, p, value string) (Meta, Meta, error) {
	prev, _ := b.Get(ctx, p)
	cur, err := b.Put(ctx, p, value)
	return prev.Meta, cur, err
}

// Health 는 OpenBao 봉인·초기화 상태다.
func (b *BaoStore) Health(ctx context.Context) error {
	code, err := b.do(ctx, http.MethodGet, "sys/health", nil, nil)
	if err != nil && code == 0 {
		return err
	}
	if code != http.StatusOK && code != 0 {
		return fmt.Errorf("openbao health %d", code)
	}
	return nil
}

// RenewLoop 는 주기(periodic) 토큰을 every 마다 갱신한다.
func (b *BaoStore) RenewLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_, _ = b.do(ctx, http.MethodPost, "auth/token/renew-self", map[string]any{}, nil)
		}
	}
}
