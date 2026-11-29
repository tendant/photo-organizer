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
	garbage := filepath.Join(lib, "c.mp3")
	writeFile(t, garbage, "not an mp3 at all")

	out, code := runCLIWithHome(t, home, "fix-music-tags", lib, "--apply", "--no-progress")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if title, _, _ := readTags(t, v24); title != "周杰伦" {
		t.Errorf("v2.4 title = %q", title)
	}
	if b, _ := os.ReadFile(garbage); string(b) != "not an mp3 at all" {
		t.Error("a non-MP3 file must not be touched")
	}
}

func TestFixID3v2UnsynchronisedExtendedAndV22(t *testing.T) {
	// v2.3 with the unsynchronisation flag and an FF 00 pair inside a frame.
	frame := func(id string, body []byte) []byte {
		n := len(body)
		return append(append([]byte(id), byte(n>>24), byte(n>>16), byte(n>>8), byte(n), 0, 0), body...)
	}
	title := append([]byte{0}, []byte(gbk(t, "周杰伦"))...)
	apic := frame("APIC", []byte{0, 'i', 0xFF, 0x00, 0xFF, 0x00, 'x'})
	body := append(frame("TIT2", title), apic...)
	synced := body
	var unsynced []byte
	for _, b := range synced {
		unsynced = append(unsynced, b)
		if b == 0xFF {
			unsynced = append(unsynced, 0)
		}
	}
	ext := []byte{0, 0, 0, 6, 0, 0, 0, 0, 0, 0} // v2.3 extended header, size 6
	tag := append([]byte{'I', 'D', '3', 3, 0, 0x80 | 0x40}, putSyncsafe(len(ext)+len(unsynced)+64)...)
	tag = append(tag, ext...)
	tag = append(tag, unsynced...)
	tag = append(tag, make([]byte, 64)...)
	out, changes, _, reason := fixID3v2Tag(tag, false)
	if reason != "" || len(changes) != 1 || out[3] != 3 || out[5] != 0 {
		t.Fatalf("reason=%q changes=%+v", reason, changes)
	}
	if !bytes.Contains(out, []byte{0xFF, 0x00, 0xFF, 0x00}) || bytes.Contains(out, []byte{0xFF, 0x00, 0x00, 0xFF}) {
		t.Error("the picture bytes must be kept as they were before unsynchronisation")
	}
	if m, err := tag2(out); err != nil || m.Title() != "周杰伦" {
		t.Errorf("title after repair: %v %v", m, err)
	}

	// v2.4 with the tag-level flag: each frame is unsynchronised on its own and sized as such.
	t4title := append([]byte{0}, []byte(gbk(t, "周杰伦"))...)
	t4apic := []byte{0, 'i', 0xFF, 0x00, 0x00, 'x'} // FF 00 here is the unsynchronised FF
	f4 := func(id string, b []byte) []byte {
		return append(append([]byte(id), putSyncsafe(len(b))...), append([]byte{0, 0}, b...)...)
	}
	b4 := append(f4("TIT2", t4title), f4("APIC", t4apic)...)
	t4 := append([]byte{'I', 'D', '3', 4, 0, 0x80}, putSyncsafe(len(b4)+32)...)
	t4 = append(append(t4, b4...), make([]byte, 32)...)
	out4, ch4, _, why4 := fixID3v2Tag(t4, false)
	if why4 != "" || len(ch4) != 1 || out4[5] != 0 || !bytes.Contains(out4, []byte{0xFF, 0x00, 'x'}) {
		t.Fatalf("v2.4 unsync: reason=%q changes=%+v", why4, ch4)
	}

	// ID3v2.2: three-letter frames, converted to v2.3.
	f22 := func(id string, body []byte) []byte {
		n := len(body)
		return append(append([]byte(id), byte(n>>16), byte(n>>8), byte(n)), body...)
	}
	b22 := append(f22("TT2", append([]byte{0}, []byte(gbk(t, "天鹅之旅"))...)), f22("TP1", append([]byte{0}, []byte(gbk(t, "许巍"))...))...)
	b22 = append(b22, f22("PIC", []byte{0, 'J', 'P', 'G', 3, 0, 1, 2, 3})...)
	t22 := append([]byte{'I', 'D', '3', 2, 0, 0}, putSyncsafe(len(b22))...)
	t22 = append(t22, b22...)
	out, changes, _, reason = fixID3v2Tag(t22, false)
	if reason != "" || len(changes) != 2 || out[3] != 3 || !bytes.Contains(out, []byte("image/jpeg")) {
		t.Fatalf("v2.2: reason=%q changes=%+v", reason, changes)
	}
	m, err := tag2(out)
	if err != nil || m.Title() != "天鹅之旅" || m.Artist() != "许巍" {
		t.Errorf("v2.2 result: %v %v", m, err)
	}
	// An unknown v2.2 frame is never dropped silently.
	odd := append([]byte{'I', 'D', '3', 2, 0, 0}, putSyncsafe(len(b22)+10)...)
	odd = append(odd, b22...)
	odd = append(odd, f22("ZZZ", []byte{1, 2, 3, 4})...)
	if out, _, _, reason := fixID3v2Tag(odd, false); out != nil || !strings.Contains(reason, "ZZZ") {
		t.Errorf("unknown frame: out=%v reason=%q", out != nil, reason)
	}
}

func tag2(b []byte) (tag.Metadata, error) { return tag.ReadFrom(bytes.NewReader(b)) }

func TestFixMusicTagsID3v1Only(t *testing.T) {
	home := t.TempDir()
	lib := filepath.Join(home, "music")
	p := filepath.Join(lib, "x.mp3")
	v1 := make([]byte, 128)
	copy(v1, "TAG")
	copy(v1[3:], gbk(t, "天鹅之旅"))
	copy(v1[33:], gbk(t, "许巍"))
	copy(v1[63:], "Plain")
	copy(v1[93:], "2002")
	v1[126] = 7
	audio := bytes.Repeat([]byte{0xFF, 0xFB, 0x90, 0x00}, 300)
	writeFile(t, p, string(audio)+string(v1))

	out, code := runCLIWithHome(t, home, "fix-music-tags", lib, "--apply", "--no-progress")
	if code != 0 || !strings.Contains(out, "Tags to repair: 1 files") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	title, artist, album := readTags(t, p)
	if title != "天鹅之旅" || artist != "许巍" || album != "Plain" {
		t.Errorf("tags: %q / %q / %q", title, artist, album)
	}
	b, _ := os.ReadFile(p)
	if !bytes.Equal(b[10+syncsafe(b[6:10]):], append(audio, v1...)) {
		t.Error("audio and the ID3v1 tag must be kept unchanged after the new tag")
	}
	if out, _ := runCLIWithHome(t, home, "fix-music-tags", lib, "--no-progress"); !strings.Contains(out, "Tags to repair: 0 files") {
		t.Errorf("second run should find nothing:\n%s", out)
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

func TestFixID3v24GBKLabelledUTF8AndFFPadding(t *testing.T) {
	fr := func(id string, body []byte) []byte {
		return append(append([]byte(id), putSyncsafe(len(body))...), append([]byte{0, 0}, body...)...)
	}
	frames := append(fr("TIT2", append([]byte{3}, []byte(gbk(t, "寂寞包厢"))...)), fr("TRCK", []byte{0, '1'})...)
	body := append(frames, bytes.Repeat([]byte{0xFF}, 20)...) // 0xFF padding instead of zeros
	tg := append([]byte{'I', 'D', '3', 4, 0, 0}, putSyncsafe(len(body))...)
	tg = append(tg, body...)
	out, ch, _, why := fixID3v2Tag(tg, false)
	if why != "" || len(ch) != 1 {
		t.Fatalf("reason=%q changes=%+v", why, ch)
	}
	if m, err := tag2(out); err != nil || m.Title() != "寂寞包厢" {
		t.Errorf("title: %v %v", m, err)
	}
}
