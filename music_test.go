package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// id3 builds a minimal ID3v2.3 tag followed by a little fake audio.
func id3(frames map[string]string) string {
	var body strings.Builder
	for _, id := range []string{"TIT2", "TPE1", "TALB", "TRCK", "TYER"} {
		v, ok := frames[id]
		if !ok {
			continue
		}
		n := len(v) + 1
		body.WriteString(id)
		body.Write([]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n), 0, 0, 0})
		body.WriteString(v)
	}
	n := body.Len()
	head := []byte{'I', 'D', '3', 3, 0, 0, byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
	return string(head) + body.String() + strings.Repeat("\xff\xfb\x90\x00", 64)
}

func TestMusicNameHelpers(t *testing.T) {
	if got := cleanPathPart(`AC/DC: Back "In" Black?`); got != "AC_DC_ Back _In_ Black_" {
		t.Errorf("cleanPathPart = %q", got)
	}
	if got := cleanPathPart("  ..Name.. "); got != "Name" {
		t.Errorf("cleanPathPart trims dots and spaces, got %q", got)
	}
	if n := trackFromFileName("07 - Dives"); n != 7 {
		t.Errorf("track = %d", n)
	}
	if n := trackFromFileName("2014 - Live"); n != 0 {
		t.Errorf("a year is not a track number, got %d", n)
	}
	if got := titleFromFileName("03-alvvays-red_planet"); got != "alvvays-red_planet" {
		t.Errorf("title = %q", got)
	}
	if got := musicFileName(musicInfo{title: "Dives", track: 7, disc: 2, discs: 2}, "x.flac"); got != "2-07 Dives.flac" {
		t.Errorf("multi-disc name = %q", got)
	}
	if !isCoverArt("Folder.JPG") || !isCoverArt("AlbumArt_{ABC}_Large.jpg") || isCoverArt("IMG_1.jpg") {
		t.Error("cover art detection is wrong")
	}
}

func TestOrganizeMusicByTagsWithFallbackAndCoverArt(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "Alvvays", "01-adult.mp3"), id3(map[string]string{"TIT2": "Adult Diversion", "TPE1": "Alvvays", "TALB": "Alvvays", "TRCK": "1/9", "TYER": "2014"}))
	writeFile(t, filepath.Join(src, "Alvvays", "02-archie.mp3"), id3(map[string]string{"TIT2": "Archie, Marry Me", "TPE1": "Alvvays", "TALB": "Alvvays", "TRCK": "2/9", "TYER": "2014"}))
	writeFile(t, filepath.Join(src, "Alvvays", "cover.jpg"), "cover-art")
	writeFile(t, filepath.Join(src, "Alvvays", "IMG_1.jpg"), "a photo, not artwork")
	writeFile(t, filepath.Join(src, "Old songs", "03 - Mystery.mp3"), "no tags here")
	// A folder that holds songs of two albums: its artwork cannot be assigned.
	writeFile(t, filepath.Join(src, "Mixed", "a.mp3"), id3(map[string]string{"TIT2": "A", "TPE1": "X", "TALB": "One"}))
	writeFile(t, filepath.Join(src, "Mixed", "b.mp3"), id3(map[string]string{"TIT2": "B", "TPE1": "X", "TALB": "Two"}))
	writeFile(t, filepath.Join(src, "Mixed", "folder.jpg"), "mixed-cover")

	out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	got := map[string]bool{}
	for _, f := range listFiles(t, lib) {
		got[f] = true
	}
	for _, want := range []string{
		"Alvvays/Alvvays (2014)/01 Adult Diversion.mp3",
		"Alvvays/Alvvays (2014)/02 Archie, Marry Me.mp3",
		"Alvvays/Alvvays (2014)/cover.jpg",
		"Unknown Artist/Old songs/03 Mystery.mp3",
		"X/One/A.mp3",
		"X/Two/B.mp3",
	} {
		if !got[want] {
			t.Errorf("missing %s; library has %v", want, got)
		}
	}
	for f := range got {
		if strings.HasSuffix(f, "IMG_1.jpg") || strings.HasSuffix(f, "folder.jpg") {
			t.Errorf("%s must not be copied", f)
		}
	}
	if !exists(filepath.Join(src, "Alvvays", "01-adult.mp3")) {
		t.Error("the source must be left alone")
	}
}

func TestOrganizeMusicRejectsDateLayoutAndSkipsPhotosAndVideos(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "song.mp3"), id3(map[string]string{"TIT2": "S", "TPE1": "A", "TALB": "B"}))
	writeFile(t, filepath.Join(src, "IMG_20240315_101010.jpg"), "photo")
	writeFile(t, filepath.Join(src, "clip.mp4"), "video")
	if _, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--layout", "month", "--no-progress"); code == 0 {
		t.Error("--layout must be refused with --type music")
	}
	if out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := strings.Join(listFiles(t, lib), ","); got != "A/B/S.mp3" {
		t.Errorf("only the song belongs in the music library, got %s", got)
	}
	if _, err := os.Stat(filepath.Join(src, "clip.mp4")); err != nil {
		t.Error("the video must stay in the source")
	}
}

func TestMusicGarbledTagsAndArtistFromFileName(t *testing.T) {
	if !looksGarbled("·¶±ù±ùxialala.com") || !looksGarbled("bad\uFFFDtext") {
		t.Error("mojibake must be detected")
	}
	for _, ok := range []string{"Éthiopiques 4", "Sérénade à Montréal", "Beyoncé", "许巍", "Mörsin"} {
		if looksGarbled(ok) {
			t.Errorf("%q is real text", ok)
		}
	}
	if a, ti, ok := artistTitleFromFileName("07 - 许巍 - 天鹅之旅"); !ok || a != "许巍" || ti != "天鹅之旅" {
		t.Errorf("artist/title = %q / %q / %v", a, ti, ok)
	}
	if _, _, ok := artistTitleFromFileName("01 - Spring Manifestations"); ok {
		t.Error("a plain track title has no artist")
	}
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "Loose", "许巍 - 天鹅之旅.mp3"), "no tags")
	if out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := strings.Join(listFiles(t, lib), ","); got != "许巍/Loose/天鹅之旅.mp3" {
		t.Errorf("got %s", got)
	}
}
