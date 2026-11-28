package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhowden/tag"
)

func readTags(t *testing.T, path string) (title, artist, album string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m.Title(), m.Artist(), m.Album()
}

func audioAfterTag(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b[10+syncsafe(b[6:10]):]
}

func TestFixID3v2TagRewritesOnlyMislabelledFrames(t *testing.T) {
	file := id3(map[string]string{"TIT2": gbk(t, "天鹅之旅"), "TPE1": gbk(t, "许巍"), "TALB": "Plain Album", "TYER": "2002"})
	tagLen := 10 + syncsafe([]byte(file[6:10]))
	out, changes, _, reason := fixID3v2Tag([]byte(file[:tagLen]), false)
	if reason != "" || len(changes) != 2 {
		t.Fatalf("reason=%q changes=%+v", reason, changes)
	}
	m, err := tag.ReadFrom(bytes.NewReader(append(out, file[tagLen:]...)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Title() != "天鹅之旅" || m.Artist() != "许巍" || m.Album() != "Plain Album" {
		t.Errorf("got %q / %q / %q", m.Title(), m.Artist(), m.Album())
	}
	if len(out) != tagLen { // it fits in the old padding, so the audio does not move
		t.Logf("tag length changed %d -> %d", tagLen, len(out))
	}
	// Real European Latin-1 text is not a candidate.
	eu := id3(map[string]string{"TIT2": "S\xe9r\xe9nade \xe0 Montr\xe9al", "TPE1": "Beyonc\xe9"})
	n := 10 + syncsafe([]byte(eu[6:10]))
	if out, ch, _, _ := fixID3v2Tag([]byte(eu[:n]), false); out != nil || len(ch) != 0 {
		t.Errorf("European text must be left alone: %+v", ch)
	}
	// Nothing left to change on a second pass.
	if again, ch, _, _ := fixID3v2Tag(out, false); again != nil || len(ch) != 0 {
		t.Errorf("second pass changed %+v", ch)
	}
}

func TestFixMusicTagsCLIPreviewApplyAndIdempotent(t *testing.T) {
	home := t.TempDir()
	lib := filepath.Join(home, "Library", "music")
	p := filepath.Join(lib, "许巍", "时光漫步", "01 天鹅之旅.mp3")
	writeFile(t, p, id3(map[string]string{"TIT2": gbk(t, "天鹅之旅"), "TPE1": gbk(t, "许巍"), "TALB": gbk(t, "时光漫步"), "TRCK": "1"}))
	ok := filepath.Join(lib, "A", "B", "ok.mp3")
	writeFile(t, ok, id3(map[string]string{"TIT2": "Fine", "TPE1": "A", "TALB": "B"}))
	old := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(p, old, old)
	before, _ := os.ReadFile(p)
	audio := audioAfterTag(t, p)

	if out, code := runCLIWithHome(t, home, "fix-music-tags", lib, "--no-progress"); code != 0 || !strings.Contains(out, "Tags to repair: 1 files") || !strings.Contains(out, "Preview only") {
		t.Fatalf("preview exit %d:\n%s", code, out)
	}
	if now, _ := os.ReadFile(p); !bytes.Equal(now, before) {
		t.Fatal("the preview must not change the file")
	}

	if out, code := runCLIWithHome(t, home, "fix-music-tags", lib, "--apply", "--no-progress"); code != 0 {
		t.Fatalf("apply exit %d:\n%s", code, out)
	}
	title, artist, album := readTags(t, p)
	if title != "天鹅之旅" || artist != "许巍" || album != "时光漫步" {
		t.Errorf("tags after repair: %q / %q / %q", title, artist, album)
	}
	if !bytes.Equal(audioAfterTag(t, p), audio) {
		t.Error("the audio data must be unchanged")
	}
	if st, _ := os.Stat(p); !st.ModTime().After(old) {
		t.Errorf("modified time should move forward so a player rescans, got %v", st.ModTime())
	}
	if left := tmpFilesUnder(t, lib); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
	if out, _ := runCLIWithHome(t, home, "fix-music-tags", lib, "--no-progress"); !strings.Contains(out, "Tags to repair: 0 files") {
		t.Errorf("second run should find nothing:\n%s", out)
	}
	// organize now reads the repaired file the same way.
	if mi := readMusicInfo(p); mi.artist != "许巍" || mi.title != "天鹅之旅" {
		t.Errorf("readMusicInfo = %+v", mi)
	}
}

func TestFixMusicTagsID3v24AndSkipsUnsupportedLayouts(t *testing.T) {
	home := t.TempDir()
	lib := filepath.Join(home, "music")
	v24 := filepath.Join(lib, "a.mp3")
	f := []byte(id3(map[string]string{"TIT2": gbk(t, "周杰伦")}))
	f[3] = 4 // ID3v2.4: UTF-8 text, syncsafe frame sizes (this one is small)
	writeFile(t, v24, string(f))
	unsync := filepath.Join(lib, "b.mp3")
	g := []byte(id3(map[string]string{"TIT2": gbk(t, "周杰伦")}))
	g[5] = 0x80 // unsynchronisation flag
	writeFile(t, unsync, string(g))
	garbage := filepath.Join(lib, "c.mp3")
	writeFile(t, garbage, "not an mp3 at all")

	out, code := runCLIWithHome(t, home, "fix-music-tags", lib, "--apply", "--no-progress")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if title, _, _ := readTags(t, v24); title != "周杰伦" {
		t.Errorf("v2.4 title = %q", title)
	}
	if b, _ := os.ReadFile(unsync); !bytes.Equal(b, g) {
		t.Error("an unsynchronised tag must not be touched")
	}
	if !strings.Contains(out, "unsynchronised or extended tag") {
		t.Errorf("the skipped file should be reported:\n%s", out)
	}
}

func TestFixMusicTagsCancelledLeavesFileAndNoTemp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.mp3")
	writeFile(t, p, id3(map[string]string{"TIT2": gbk(t, "周杰伦")}))
	before, _ := os.ReadFile(p)
	o := inspectMP3(p)
	if len(o.changes) != 1 {
		t.Fatalf("changes = %+v", o.changes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rewriteMP3Tag(ctx, o); err == nil {
		t.Fatal("a cancelled rewrite must fail")
	}
	if now, _ := os.ReadFile(p); !bytes.Equal(now, before) {
		t.Error("the original must be untouched")
	}
	if left := tmpFilesUnder(t, dir); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}
