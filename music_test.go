package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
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

func le16(n int) []byte { return []byte{byte(n), byte(n >> 8)} }
func le32(n int) []byte { return []byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)} }
func le64(n int) []byte { return append(le32(n), 0, 0, 0, 0) }

func utf16le(s string) []byte {
	var b []byte
	for _, r := range s {
		b = append(b, byte(r), byte(r>>8))
	}
	return append(b, 0, 0)
}

// apeFile is fake audio followed by an APEv2 tag (items, then the 32-byte footer).
func apeFile(items map[string]string, id3v1 bool) string {
	var body []byte
	for _, k := range []string{"Artist", "Album", "Title", "Track", "Year"} {
		v, ok := items[k]
		if !ok {
			continue
		}
		body = append(body, le32(len(v))...)
		body = append(body, le32(0)...)
		body = append(body, []byte(k)...)
		body = append(body, 0)
		body = append(body, []byte(v)...)
	}
	footer := append([]byte("APETAGEX"), le32(2000)...)
	footer = append(footer, le32(len(body)+32)...)
	footer = append(footer, le32(len(items))...)
	footer = append(footer, le32(0)...)
	footer = append(footer, make([]byte, 8)...)
	out := append([]byte(strings.Repeat("MAC audio ", 50)), body...)
	out = append(out, footer...)
	if id3v1 {
		out = append(out, make([]byte, 128)...)
	}
	return string(out)
}

var (
	testASFHeader  = []byte{0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	testASFContent = []byte{0x33, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	testASFExtend  = []byte{0x40, 0xA4, 0xD0, 0xD2, 0x07, 0xE3, 0xD2, 0x11, 0x97, 0xF0, 0x00, 0xA0, 0xC9, 0x5E, 0xA8, 0x50}
)

func asfObject(guid, payload []byte) []byte {
	o := append(append([]byte{}, guid...), le64(24+len(payload))...)
	return append(o, payload...)
}

// asfFile builds a WMA header holding a content description and an extended description.
func asfFile(title, author, album, albumArtist string, track, year int) string {
	t, a := utf16le(title), utf16le(author)
	content := append(append(append(append(append(le16(len(t)), le16(len(a))...), le16(0)...), le16(0)...), le16(0)...), t...)
	content = append(content, a...)

	desc := func(name string, typ int, val []byte) []byte {
		n := utf16le(name)
		d := append(append(le16(len(n)), n...), le16(typ)...)
		return append(append(d, le16(len(val))...), val...)
	}
	ext := le16(4)
	ext = append(ext, desc("WM/AlbumTitle", 0, utf16le(album))...)
	ext = append(ext, desc("WM/AlbumArtist", 0, utf16le(albumArtist))...)
	ext = append(ext, desc("WM/TrackNumber", 3, le32(track))...)
	ext = append(ext, desc("WM/Year", 0, utf16le(itoa(year)))...)

	objs := append(asfObject(testASFContent, content), asfObject(testASFExtend, ext)...)
	h := append(append([]byte{}, testASFHeader...), le64(30+len(objs))...)
	h = append(h, le32(2)...)
	h = append(h, 1, 2)
	return string(append(append(h, objs...), []byte(strings.Repeat("audio", 100))...))
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestReadAPEAndWMATags(t *testing.T) {
	dir := t.TempDir()
	for _, withV1 := range []bool{false, true} {
		p := filepath.Join(dir, "a.ape")
		writeFile(t, p, apeFile(map[string]string{"Artist": "Sleater-Kinney", "Album": "No Cities to Love", "Title": "Bury Our Friends", "Track": "2/10", "Year": "2015"}, withV1))
		got, ok := readAPETags(p)
		if !ok || got.artist != "Sleater-Kinney" || got.album != "No Cities to Love" || got.title != "Bury Our Friends" || got.track != 2 || got.year != 2015 {
			t.Errorf("ape (id3v1=%v): %+v ok=%v", withV1, got, ok)
		}
	}
	p := filepath.Join(dir, "a.wma")
	writeFile(t, p, asfFile("给我", "刘若英", "年华", "刘若英", 7, 2005))
	got, ok := readASFTags(p)
	if !ok || got.title != "给我" || got.artist != "刘若英" || got.album != "年华" || got.albumArtist != "刘若英" || got.track != 7 || got.year != 2005 {
		t.Errorf("wma: %+v ok=%v", got, ok)
	}
	writeFile(t, filepath.Join(dir, "bad.wma"), "not an asf file")
	writeFile(t, filepath.Join(dir, "bad.ape"), "not an ape file")
	if _, ok := readASFTags(filepath.Join(dir, "bad.wma")); ok {
		t.Error("garbage must give no WMA tags")
	}
	if _, ok := readAPETags(filepath.Join(dir, "bad.ape")); ok {
		t.Error("garbage must give no APE tags")
	}
}

func TestOrganizeMusicFilesWMAAndAPEByTheirTags(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "disc", "x.wma"), asfFile("给我", "刘若英", "年华", "", 7, 2005))
	writeFile(t, filepath.Join(src, "disc", "y.ape"), apeFile(map[string]string{"Artist": "Sleater-Kinney", "Album": "No Cities to Love", "Title": "Fade", "Track": "4", "Year": "2015"}, false))
	if out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	got := map[string]bool{}
	for _, f := range listFiles(t, lib) {
		got[f] = true
	}
	for _, want := range []string{"刘若英/年华 (2005)/07 给我.wma", "Sleater-Kinney/No Cities to Love (2015)/04 Fade.ape"} {
		if !got[want] {
			t.Errorf("missing %s; have %v", want, got)
		}
	}
}

func gbk(t *testing.T, s string) string {
	t.Helper()
	b, err := simplifiedchinese.GBK.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRecoverGBKTags(t *testing.T) {
	// ID3v2 text labelled ISO-8859-1 arrives as one rune per byte.
	latin1 := func(b string) string {
		r := make([]rune, len(b))
		for i := 0; i < len(b); i++ {
			r[i] = rune(b[i])
		}
		return string(r)
	}
	for _, want := range []string{"许巍", "周杰伦", "天鹅之旅", "刘若英 - 年华", "Jay 周杰伦"} {
		raw := gbk(t, want)
		if got := recoverLegacyText(latin1(raw), false); got != want {
			t.Errorf("latin-1 view of %q recovered as %q", want, got)
		}
		if got := recoverLegacyText(raw, false); got != want { // ID3v1: raw bytes
			t.Errorf("raw bytes of %q recovered as %q", want, got)
		}
	}
	for _, same := range []string{"Éthiopiques 4", "Sérénade à Montréal", "Beyoncé", "Mörsin", "Augé", "许巍", "plain ascii", "été", "Café del Mar"} {
		if got := recoverLegacyText(same, false); got != same {
			t.Errorf("%q must be left alone, got %q", same, got)
		}
	}
}

func TestOrganizeMusicGBKTagsFiledAsChinese(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "disc", "01.mp3"), id3(map[string]string{
		"TIT2": gbk(t, "天鹅之旅"), "TPE1": gbk(t, "许巍"), "TALB": gbk(t, "时光漫步"), "TRCK": "1", "TYER": "2002"}))
	if out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := strings.Join(listFiles(t, lib), ","); got != "许巍/时光漫步 (2002)/01 天鹅之旅.mp3" {
		t.Errorf("got %s", got)
	}
}

func sjis(t *testing.T, s string) string {
	t.Helper()
	b, err := japanese.ShiftJIS.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func eucjp(t *testing.T, s string) string {
	t.Helper()
	b, err := japanese.EUCJP.NewEncoder().String(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func latin1View(b string) string {
	r := make([]rune, len(b))
	for i := 0; i < len(b); i++ {
		r[i] = rune(b[i])
	}
	return string(r)
}

func TestRecoverJapaneseTags(t *testing.T) {
	for _, want := range []string{"宇多田ヒカル", "ありがとう", "久石譲 - もののけ姫", "モーニング娘。", "ビジリバ"} {
		if got := recoverLegacyText(latin1View(sjis(t, want)), false); got != want {
			t.Errorf("shift-jis %q recovered as %q", want, got)
		}
		if got := recoverLegacyText(sjis(t, want), false); got != want { // ID3v1 raw bytes
			t.Errorf("shift-jis raw %q recovered as %q", want, got)
		}
		if strings.ContainsAny(want, "ヒカルありがとうビジリバモニング娘もののけ姫ー") && !strings.ContainsAny(want, "宇久石譲娘姫") {
			// kana-only text is identical in EUC-JP and GB2312, so GBK reads it correctly
			if got := recoverLegacyText(latin1View(eucjp(t, want)), false); got != want {
				t.Errorf("euc-jp kana %q recovered as %q", want, got)
			}
		}
	}
	// Kanji-only Japanese is ambiguous with Chinese, and Chinese wins: GBK accepts the bytes.
	// What matters is that Chinese is never turned into Japanese.
	// Chinese must keep winning over a Japanese reading.
	for _, want := range []string{"许巍", "周杰伦", "天鹅之旅"} {
		if got := recoverLegacyText(latin1View(gbk(t, want)), true); got != want {
			t.Errorf("chinese %q read as %q even with a Japanese hint", want, got)
		}
	}
}

func TestOrganizeMusicJapaneseTagsFiledAsJapanese(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	lib := filepath.Join(home, "Library", "music")
	writeFile(t, filepath.Join(src, "disc", "01.mp3"), id3(map[string]string{
		"TIT2": sjis(t, "ありがとう"), "TPE1": sjis(t, "宇多田ヒカル"), "TALB": sjis(t, "初恋"), "TRCK": "3", "TYER": "2001"}))
	if out, code := runCLIWithHome(t, home, "organize", src, "--dest", lib, "--type", "music", "--apply", "--no-progress"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if got := strings.Join(listFiles(t, lib), ","); !strings.HasPrefix(got, "宇多田ヒカル/") || !strings.Contains(got, "03 ありがとう.mp3") {
		t.Errorf("got %s", got)
	}
}

// Simplified Chinese that contains a hiragana "の" (common in site names) must stay Chinese
// even when the folder name has kana too.
func TestRecoverChineseWithHiraganaStaysChinese(t *testing.T) {
	for _, want := range []string{"应许之地 风の轩音乐世界 www.7765.com", "铁之贝克", "风の轩"} {
		for _, jp := range []bool{false, true} {
			if got := recoverLegacyText(latin1View(gbk(t, want)), jp); got != want {
				t.Errorf("jp=%v: %q recovered as %q", jp, want, got)
			}
		}
	}
}

// Traditional Chinese written as GBK (lead bytes 0x81-0xA0) must not be rejected.
func TestRecoverTraditionalChineseGBK(t *testing.T) {
	for _, want := range []string{"張國榮", "寶兒", "周杰倫", "鄧麗君"} {
		if got := recoverLegacyText(latin1View(gbk(t, want)), false); got != want {
			t.Errorf("traditional %q recovered as %q", want, got)
		}
	}
}

func TestMusicFolderDoesNotRepeatTheYear(t *testing.T) {
	if got := musicFolder(musicInfo{artist: "A", album: "Unknown Album (1972)", year: 1972}); got != "A/Unknown Album (1972)" {
		t.Errorf("got %s", got)
	}
	if got := musicFolder(musicInfo{artist: "A", album: "Album", year: 1972}); got != "A/Album (1972)" {
		t.Errorf("got %s", got)
	}
}

func TestRecoverLegacyTextLeavesAccentedEuropeanNames(t *testing.T) {
	for _, s := range []string{"H\xe9l\xe8ne S\xe9gara", "Beyonc\xe9 Knowles", "Caf\xe9 del Mar", "Mot\xf6rhead"} {
		in := latin1String([]byte(s))
		if got := recoverLegacyText(in, false); got != in {
			t.Errorf("%q became %q", in, got)
		}
	}
}
