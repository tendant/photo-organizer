package main

import (
	"bytes"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testAudio(seed int64, n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(seed)).Read(b)
	return b
}

// id3v23 builds an ID3v2.3 tag with a TIT2 frame padded to total bytes.
func id3v23(title string, total int) []byte {
	body := append([]byte{0}, title...)
	frame := append([]byte("TIT2"), 0, 0, 0, byte(len(body)), 0, 0)
	frame = append(frame, body...)
	frame = append(frame, make([]byte, total-10-len(frame))...)
	return append(append([]byte("ID3"), 3, 0, 0), append(putSyncsafe(len(frame)), frame...)...)
}

func v1Tag() []byte {
	b := make([]byte, 128)
	copy(b, "TAG")
	return b
}

func TestAudioSpanIgnoresID3v2FooterAndID3v1(t *testing.T) {
	audio := testAudio(1, 8000)
	hdr := append([]byte("ID3"), 4, 0, 0x10)
	hdr = append(hdr, putSyncsafe(20)...)
	v24 := append(append(hdr, make([]byte, 20)...), []byte("3DI\x04\x00\x10\x00\x00\x00\x14")...)
	cases := map[string][]byte{
		"bare":    audio,
		"v2.3":    append(id3v23("a", 300), audio...),
		"v2.4+ft": append(v24, audio...),
		"v1":      append(append([]byte{}, audio...), v1Tag()...),
		"both":    append(append(id3v23("b", 64), audio...), v1Tag()...),
	}
	want, _ := func() (string, int64) { p := writeTemp(t, audio); h, n, _ := audioHash(p); return h, n }()
	for name, data := range cases {
		h, n, ok := audioHash(writeTemp(t, data))
		if !ok || h != want || n != int64(len(audio)) {
			t.Errorf("%s: ok=%v len=%d, want audio only (%d)", name, ok, n, len(audio))
		}
	}
	if _, _, ok := audioHash(writeTemp(t, append(id3v23("x", 100), 1, 2, 3))); ok {
		t.Error("a file with almost no audio must not be matched")
	}
}

func writeTemp(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.mp3")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPruneAudioMatchAcceptsRewrittenTagsOnly(t *testing.T) {
	f := manifestFixture(t)
	same := testAudio(1, 20000)
	writeFile(t, filepath.Join(f.src, "same.mp3"), string(append(id3v23("old", 128), same...)))
	writeFile(t, filepath.Join(f.lib, "A/same.mp3"), string(append(id3v23("new title", 400), same...)))
	writeFile(t, filepath.Join(f.bak, "A/same.mp3"), string(append(id3v23("new title", 400), same...)))

	writeFile(t, filepath.Join(f.src, "otheraudio.mp3"), string(append(id3v23("t", 128), testAudio(2, 20000)...)))
	writeFile(t, filepath.Join(f.lib, "A/otheraudio.mp3"), string(append(id3v23("t", 400), testAudio(3, 20000)...)))
	writeFile(t, filepath.Join(f.bak, "A/otheraudio.mp3"), string(append(id3v23("t", 400), testAudio(3, 20000)...)))

	nobak := testAudio(4, 20000)
	writeFile(t, filepath.Join(f.src, "nobackup.mp3"), string(append(id3v23("o", 128), nobak...)))
	writeFile(t, filepath.Join(f.lib, "A/nobackup.mp3"), string(append(id3v23("p", 400), nobak...)))
	scanAll(t, f)

	// Without the flag the rewritten tags make every file look different.
	rep := filepath.Join(filepath.Dir(f.src), "audio.csv")
	if err := runPruneSources(f.mArgs("--report", rep, "--holding", f.hold, "--apply")); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"same.mp3", "otheraudio.mp3", "nobackup.mp3"} {
		if !exists(filepath.Join(f.src, n)) {
			t.Fatalf("%s moved without --audio-match", n)
		}
	}

	if err := runPruneSources(f.mArgs("--audio-match", "--report", rep)); err != nil {
		t.Fatal(err)
	}
	csv, _ := os.ReadFile(rep)
	if !strings.Contains(string(csv), "same.mp3,") || !bytes.Contains(csv, []byte(",audio")) {
		t.Fatalf("report should mark the audio match:\n%s", csv)
	}
	if err := runPruneSources(f.mArgs("--from-report", rep, "--holding", f.hold, "--apply")); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(f.src, "same.mp3")) {
		t.Error("an MP3 with the same audio in library and backup should have moved")
	}
	for _, n := range []string{"otheraudio.mp3", "nobackup.mp3"} {
		if !exists(filepath.Join(f.src, n)) {
			t.Errorf("%s must stay: different audio or no backup copy", n)
		}
	}
}

func TestPruneAudioMatchNeedsManifestMode(t *testing.T) {
	f := newSrcPruneFixture(t)
	if err := runPruneSources(f.args("--audio-match")); err == nil || !strings.Contains(err.Error(), "audio-match") {
		t.Fatalf("want an error for --audio-match with --verify bytes, got %v", err)
	}
}
