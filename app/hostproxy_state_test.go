package app

import (
	"os"
	"path/filepath"
	"testing"
)

type fakeAdapter struct {
	name  string
	value map[string]string
}

func (f *fakeAdapter) Name() string { return f.name }
func (f *fakeAdapter) Snapshot() (AdapterValue, error) {
	out := AdapterValue{}
	for k, v := range f.value {
		out[k] = v
	}
	return out, nil
}
func (f *fakeAdapter) Apply(url string) error {
	for k := range f.value {
		f.value[k] = url
	}
	return nil
}
func (f *fakeAdapter) Restore(original AdapterValue) error {
	for k := range f.value {
		f.value[k] = original[k]
	}
	return nil
}

func newFake() *fakeAdapter {
	return &fakeAdapter{name: "fake", value: map[string]string{"http.proxy": "", "https.proxy": ""}}
}

func TestHostManagerApplyRestore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	a := newFake()
	m := newHostManager(path, []Adapter{a}, nil)
	if err := m.Apply("http://127.0.0.1:1234"); err != nil {
		t.Fatal(err)
	}
	if a.value["http.proxy"] != "http://127.0.0.1:1234" {
		t.Fatalf("apply: %v", a.value)
	}
	m.Restore()
	if a.value["http.proxy"] != "" || a.value["https.proxy"] != "" {
		t.Fatalf("restore: %v", a.value)
	}
}

func TestHostManagerProviderChange(t *testing.T) {
	dir := t.TempDir()
	a := newFake()
	m := newHostManager(filepath.Join(dir, "state.json"), []Adapter{a}, nil)
	if err := m.Apply("http://127.0.0.1:1111"); err != nil {
		t.Fatal(err)
	}
	if err := m.Apply("http://127.0.0.1:2222"); err != nil {
		t.Fatal(err)
	}
	if a.value["http.proxy"] != "http://127.0.0.1:2222" {
		t.Fatalf("provider change: %v", a.value)
	}
	m.Restore()
	if a.value["http.proxy"] != "" {
		t.Fatalf("restore: %v", a.value)
	}
}

func TestHostManagerDoesNotClobberUserEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	a := newFake()
	m := newHostManager(path, []Adapter{a}, nil)
	if err := m.Apply("http://127.0.0.1:1111"); err != nil {
		t.Fatal(err)
	}
	a.value["http.proxy"] = "http://user.example:9999"
	m.Restore()
	if a.value["http.proxy"] != "http://user.example:9999" {
		t.Fatalf("user edit clobbered: %v", a.value)
	}
}

func TestHostManagerRecover(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	a := newFake()
	m := newHostManager(path, []Adapter{a}, nil)
	if err := m.Apply("http://127.0.0.1:1111"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	m2 := newHostManager(path, []Adapter{a}, nil)
	m2.Recover()
	if a.value["http.proxy"] != "" {
		t.Fatalf("recover: %v", a.value)
	}
}
