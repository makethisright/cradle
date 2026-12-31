package pages

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFromDir(t *testing.T) {
	t.Cleanup(Reset)

	dir := t.TempDir()
	files := map[string]string{
		"login.html":       `<html>login {{.Code}} {{.Status}} {{.Host}}</html>`,
		"unavailable.html": `<html>down {{.Code}} {{.Status}}</html>`,
		"requests.html":    `<html>req {{.Host}}</html>`,
		"splash.html":      `<html>custom splash</html>`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := Load(dir); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(Splash) != "<html>custom splash</html>" {
		t.Errorf("Splash = %q", string(Splash))
	}

	w := httptest.NewRecorder()
	Write(w, http.StatusUnauthorized, Login, Page{Host: "app.example.com"})
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "login 401 Unauthorized app.example.com") {
		t.Errorf("Login = %d %q", w.Code, w.Body.String())
	}

	Reset()
	if !strings.Contains(string(Splash), "[ cradle ]") {
		t.Errorf("after Reset, Splash = %q", string(Splash))
	}
}

func TestLoadMissingFile(t *testing.T) {
	t.Cleanup(Reset)

	dir := t.TempDir()
	if err := Load(dir); err == nil {
		t.Fatal("Load on empty dir succeeded, want error")
	}
	if !strings.Contains(string(Splash), "[ cradle ]") {
		t.Errorf("failed Load altered Splash: %q", string(Splash))
	}
}

func TestDirAndPanelFS(t *testing.T) {
	dir := t.TempDir()
	panelDir := filepath.Join(dir, "panel")
	if err := os.MkdirAll(panelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(panelDir, "panel.html"), []byte("panel"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv(EnvDir, dir)
	if got := Dir(); got != dir {
		t.Fatalf("Dir() = %q, want %q", got, dir)
	}
	pfs := PanelFS()
	if pfs == nil {
		t.Fatal("PanelFS() = nil")
	}
	data, err := fs.ReadFile(pfs, "panel.html")
	if err != nil || string(data) != "panel" {
		t.Fatalf("ReadFile(panel.html) = %q, %v", data, err)
	}

	t.Setenv(EnvDir, t.TempDir())
	if PanelFS() != nil {
		t.Errorf("PanelFS() without panel/ subdir should be nil")
	}
}
