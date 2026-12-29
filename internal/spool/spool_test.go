package spool

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestExpandStreamsBase64(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, filePrefix+"stale"), []byte("x"), 0o600)
	s, err := New(dir, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, filePrefix+"stale")); !os.IsNotExist(err) {
		t.Fatal("stale spool file kept")
	}
	for _, size := range []int{0, 1, 2, 3, chunk - 1, chunk, chunk + 1, 3*chunk + 2} {
		data := make([]byte, size)
		rand.Read(data)
		b, err := s.Create(bytes.NewReader(data), 1<<30, "image/png")
		if err != nil {
			t.Fatal(err)
		}
		body := []byte(`{"a":"` + b.DataURL() + `","b":"` + b.Marker() + `","c":"ZRSPOOLnot-a-marker"}`)
		if !Has(body) {
			t.Fatal("marker not found")
		}
		r, n, err := s.Expand(body)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		enc := base64.StdEncoding.EncodeToString(data)
		want := `{"a":"data:image/png;base64,` + enc + `","b":"` + enc + `","c":"ZRSPOOLnot-a-marker"}`
		if string(got) != want || int64(len(got)) != n || r.ReadBytes != n {
			t.Fatalf("size %d: got %d bytes (declared %d), match=%v", size, len(got), n, string(got) == want)
		}
		m, _ := s.Materialize(body)
		if string(m) != want {
			t.Fatalf("materialize size %d", size)
		}
		s.Release(b)
	}
	if s.Used() != 0 {
		t.Fatalf("used = %d after release", s.Used())
	}
}

func TestCreateLimits(t *testing.T) {
	s, _ := New(t.TempDir(), 100)
	if _, err := s.Create(bytes.NewReader(make([]byte, 60)), 50, ""); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("per-blob limit: %v", err)
	}
	a, err := s.Create(bytes.NewReader(make([]byte, 60)), 100, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(bytes.NewReader(make([]byte, 60)), 100, ""); !errors.Is(err, ErrFull) {
		t.Fatalf("spool budget: %v", err)
	}
	if s.Used() != 60 {
		t.Fatalf("used = %d", s.Used())
	}
	s.Release(a)
	if _, err := s.Create(bytes.NewReader(make([]byte, 60)), 100, ""); err != nil {
		t.Fatalf("after release: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(s.dir, "*"))
	if len(files) != 1 {
		t.Fatalf("files on disk = %v", files)
	}
}
