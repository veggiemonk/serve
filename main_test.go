package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReorderArgs(t *testing.T) {
	takesValue := map[string]bool{"p": true, "port": true, "host": true}
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{"empty", nil, []string{}},
		{"only positional", []string{"./dir"}, []string{"./dir"}},
		{"flag then positional", []string{"-p", "3000", "./dir"}, []string{"-p", "3000", "./dir"}},
		{"positional then flag", []string{"./dir", "-p", "3000"}, []string{"-p", "3000", "./dir"}},
		{"bool flag between", []string{"./dir", "--cors", "-p", "3000"}, []string{"--cors", "-p", "3000", "./dir"}},
		{"equals form", []string{"./dir", "--port=3000"}, []string{"--port=3000", "./dir"}},
		{"long form value", []string{"--host", "0.0.0.0", "./dir"}, []string{"--host", "0.0.0.0", "./dir"}},
		{"double dash terminator", []string{"-p", "3000", "--", "--weird-dir"}, []string{"-p", "3000", "--weird-dir"}},
		{"unknown flag treated as bool", []string{"--quiet", "./dir"}, []string{"--quiet", "./dir"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reorderArgs(tc.in, takesValue)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("reorderArgs(%v)\n got:  %v\n want: %v", tc.in, got, tc.want)
			}
		})
	}
}

func setupTree(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	outside := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(root, "index.html"), "<h1>root</h1>")
	write(filepath.Join(root, "regular.txt"), "ok")
	write(filepath.Join(root, ".hidden"), "secret")
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(root, "sub", "nested.txt"), "nested")
	write(filepath.Join(outside, "secret.txt"), "leaked")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	return root, outside
}

func buildTestHandler(t *testing.T, root string, opts handlerOpts) http.Handler {
	t.Helper()
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return newHandler(r, opts)
}

func do(t *testing.T, h http.Handler, path string) *http.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr.Result()
}

func TestHandler_ServesIndex(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "<h1>root</h1>" {
		t.Fatalf("body=%q", body)
	}
}

func TestHandler_ServesRegularFile(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/regular.txt")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("body=%q", body)
	}
}

func TestHandler_HidesDotfile(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/.hidden")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d, want 404", resp.StatusCode)
	}
}

func TestHandler_NoCacheHeader(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/regular.txt")
	if got := resp.Header.Get("Cache-Control"); got != "no-store, must-revalidate" {
		t.Fatalf("Cache-Control=%q", got)
	}
}

func TestHandler_CORS(t *testing.T) {
	root, _ := setupTree(t)
	t.Run("off", func(t *testing.T) {
		h := buildTestHandler(t, root, handlerOpts{})
		resp := do(t, h, "/regular.txt")
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("unexpected CORS header %q", got)
		}
	})
	t.Run("on", func(t *testing.T) {
		h := buildTestHandler(t, root, handlerOpts{cors: true})
		resp := do(t, h, "/regular.txt")
		if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("CORS header=%q", got)
		}
	})
}

func TestHandler_SymlinkEscape(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/escape")
	if resp.StatusCode == http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("symlink escape succeeded, body=%q", body)
	}
}

func TestHandler_DirectoryListing(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/sub/")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !contains(string(body), "nested.txt") {
		t.Fatalf("listing missing nested.txt: %s", body)
	}
}

func TestHandler_PathTraversal(t *testing.T) {
	root, _ := setupTree(t)
	h := buildTestHandler(t, root, handlerOpts{})
	resp := do(t, h, "/../secret.txt")
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("traversal succeeded")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
