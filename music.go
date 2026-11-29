package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dhowden/tag"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// Music is filed by what it is, not by when it was made: Artist/Album (Year)/NN Title.ext.
// Tags come from the file (ID3, MP4, FLAC, Ogg via the tag library; APEv2 and ASF/WMA via
// music_tags.go); files without tags fall back to the folder and file names.

const (
	unknownArtist = "Unknown Artist"
	unknownAlbum  = "Unknown Album"
	maxNameLen    = 120
)

// musicExts are the audio formats a music run files. .wav is not here: it is usually a
// recording or a sound effect, not a song.
var musicExts = map[string]bool{
	".mp3": true, ".m4a": true, ".flac": true, ".wma": true, ".ogg": true,
	".ape": true, ".aac": true, ".opus": true, ".aiff": true,
}

func isMusicExt(ext string) bool { return musicExts[strings.ToLower(ext)] }

// musicInfo is what decides where one song goes.
type musicInfo struct {
	artist, album, title string
	year, track, disc    int
	discs                int  // total discs when the tags say so
	tagged               bool // artist/album/title came from the file's tags
}

// readMusicInfo reads a song's tags and fills the gaps from its folder and file name.
func readMusicInfo(path string) musicInfo {
	var mi musicInfo
	if rt, ok := readRawTags(path); ok {
		jp := false
		for _, r := range filepath.Base(filepath.Dir(path)) + filepath.Base(path) {
			if isKana(r) {
				jp = true
				break
			}
		}
		mi.artist = usableTag(rt.albumArtist, jp)
		if mi.artist == "" {
			mi.artist = usableTag(rt.artist, jp)
		}
		mi.album = usableTag(rt.album, jp)
		mi.title = usableTag(rt.title, jp)
		mi.year, mi.track, mi.disc, mi.discs = rt.year, rt.track, rt.disc, rt.discs
		mi.tagged = mi.artist != "" || mi.album != "" || mi.title != ""
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if mi.artist == "" {
		// "Artist - Title" is a common file name; the artist is better than "Unknown Artist".
		if a, t, ok := artistTitleFromFileName(stem); ok {
			mi.artist = a
			if mi.title == "" {
				mi.title = t
			}
		}
	}
	if mi.title == "" {
		mi.title = titleFromFileName(stem)
	}
	if mi.track == 0 {
		mi.track = trackFromFileName(stem)
	}
	if mi.album == "" {
		mi.album = filepath.Base(filepath.Dir(path))
	}
	if mi.artist == "" {
		mi.artist = unknownArtist
	}
	return mi
}

// readRawTags reads a song's tags: the tag library first (ID3, MP4, FLAC, Ogg), then our own
// readers for APEv2 (.ape) and ASF (.wma).
func readRawTags(path string) (rawTags, bool) {
	if f, err := os.Open(path); err == nil {
		m, err := tag.ReadFrom(f)
		f.Close()
		if err == nil {
			rt := rawTags{artist: m.Artist(), albumArtist: m.AlbumArtist(), album: m.Album(), title: m.Title(), year: m.Year()}
			rt.track, _ = m.Track()
			rt.disc, rt.discs = m.Disc()
			return rt, true
		}
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ape":
		return readAPETags(path)
	case ".wma":
		return readASFTags(path)
	}
	return rawTags{}, false
}

var (
	trackPrefix = regexp.MustCompile(`^\s*(\d{1,3})\s*[-._)\s]+\s*`)
	yearInName  = regexp.MustCompile(`^(19|20)\d{2}$`)
)

// trackFromFileName returns the leading track number of "01 - Title" or "01-artist-title".
func trackFromFileName(stem string) int {
	m := trackPrefix.FindStringSubmatch(stem)
	if m == nil {
		return 0
	}
	n := 0
	fmt.Sscanf(m[1], "%d", &n)
	if n > 199 || yearInName.MatchString(m[1]) {
		return 0
	}
	return n
}

// titleFromFileName drops a leading track number.
func titleFromFileName(stem string) string {
	if t := strings.TrimSpace(trackPrefix.ReplaceAllString(stem, "")); t != "" {
		return t
	}
	return stem
}

// cleanPathPart makes a tag value safe as one folder or file name.
func cleanPathPart(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			return '_'
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, " .")
	if len(s) > maxNameLen {
		cut := maxNameLen
		for cut > 0 && !isRuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimSpace(s[:cut])
	}
	return s
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// musicFolder is Artist/Album (Year) below the library.
func musicFolder(mi musicInfo) string {
	artist := cleanPathPart(mi.artist)
	if artist == "" {
		artist = unknownArtist
	}
	album := cleanPathPart(mi.album)
	if album == "" {
		album = unknownAlbum
	}
	if suffix := fmt.Sprintf(" (%d)", mi.year); mi.year > 0 && !strings.HasSuffix(album, suffix) {
		album += suffix // not twice: a folder organised earlier already ends with its year
	}
	return filepath.Join(artist, album)
}

// musicFileName is "NN Title.ext" (with a disc prefix on multi-disc albums). Without a title the
// original name is kept.
func musicFileName(mi musicInfo, orig string) string {
	ext := filepath.Ext(orig)
	title := cleanPathPart(mi.title)
	if title == "" {
		return orig
	}
	switch {
	case mi.track > 0 && mi.discs > 1 && mi.disc > 0:
		return fmt.Sprintf("%d-%02d %s%s", mi.disc, mi.track, title, ext)
	case mi.track > 0:
		return fmt.Sprintf("%02d %s%s", mi.track, title, ext)
	}
	return title + ext
}

// isCoverArt reports album artwork that should follow the songs of its folder.
func isCoverArt(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	if ext != ".jpg" && ext != ".jpeg" && ext != ".png" {
		return false
	}
	stem := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
	switch stem {
	case "cover", "folder", "front", "back", "artwork", "album", "albumart", "thumb":
		return true
	}
	return strings.HasPrefix(stem, "albumart")
}

// usableTag trims a tag value, recovers Chinese or Japanese text stored in a legacy character
// set, and drops the value when it still looks garbled: the file and folder names are then a
// better source. jp says the song's own file or folder name contains kana, which makes a
// Japanese reading of ambiguous bytes the better guess.
func usableTag(s string, jp bool) string {
	s = recoverLegacyText(strings.TrimSpace(s), jp)
	if looksGarbled(s) {
		return ""
	}
	return s
}

// legacyBytes returns the original bytes of a tag value that was decoded as ISO-8859-1 (one
// rune per byte) or arrived raw (ID3v1), and false for text that is already real Unicode.
func legacyBytes(s string) ([]byte, bool) {
	if !utf8.ValidString(s) {
		return []byte(s), true // raw bytes from an ID3v1 tag
	}
	raw := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF {
			return nil, false // real Unicode (already Chinese or Japanese, UTF-16, UTF-8 ...)
		}
		raw = append(raw, byte(r))
	}
	return raw, true
}

func isKana(r rune) bool { return r >= 0x3040 && r <= 0x30FF }

func countKana(s string) (kana, halfWidth int) {
	for _, r := range s {
		if isKana(r) {
			kana++
		}
		if r >= 0xFF61 && r <= 0xFF9F { // half-width katakana: what Chinese bytes look like as Shift-JIS
			halfWidth++
		}
	}
	return
}

func hasHan(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// decodeClean decodes with enc and reports false on any invalid byte sequence.
func decodeClean(enc *encoding.Decoder, raw []byte) (string, bool) {
	out, err := enc.Bytes(raw)
	if err != nil || !utf8.Valid(out) || bytes.ContainsRune(out, utf8.RuneError) {
		return "", false
	}
	return string(out), true
}

// recoverLegacyText repairs old tags written in a legacy character set but labelled
// ISO-8859-1, which readers show as "ÐíÎ¡" instead of "许巍". Chinese comes first:
//   - GBK (simplified and traditional) is used whenever every byte forms a valid character and
//     the result has a Chinese character or kana, unless the bytes are clearly Japanese;
//   - they are clearly Japanese when read as Shift-JIS they give full-width kana and no
//     half-width katakana (kana only exist in Japanese; Chinese bytes read as Shift-JIS give
//     half-width katakana). Shift-JIS is then used;
//   - EUC-JP is the last resort, for kanji that GBK rejected, and only when the file or folder
//     name has kana (jp). GB2312 holds the same kana as EUC-JP, so EUC-JP kana text already
//     reads correctly as GBK, as does Chinese text containing "の".
//
// At least two non-ASCII bytes are needed. Real European text such as "Sérénade à Montréal"
// is not valid in these sets, so it is left alone.
func recoverLegacyText(s string, jp bool) string {
	raw, ok := legacyBytes(s)
	if !ok {
		return s
	}
	high := 0
	for _, b := range raw {
		if b >= 0x80 {
			high++
		}
	}
	if high < 2 {
		return s
	}
	japaneseKana := ""
	if out, ok := decodeClean(jpShiftJIS.NewDecoder(), raw); ok {
		if kana, half := countKana(out); kana > 0 && half == 0 {
			japaneseKana = out
		}
	}
	// Real GBK text has a pair of high bytes somewhere. "Hélène Ségara" is also valid GBK, but
	// only as "é"+"l" and "è"+"n" pairs with an ASCII second byte, so it is left alone.
	if out, ok := decodeClean(simplifiedchinese.GBK.NewDecoder(), raw); ok && japaneseKana == "" && hasHighPair(raw) {
		if kana, _ := countKana(out); hasHan(out) || kana > 0 {
			return out
		}
	}
	if japaneseKana != "" {
		return japaneseKana
	}
	if jp {
		if out, ok := decodeClean(jpEUCJP.NewDecoder(), raw); ok && hasHan(out) {
			if _, half := countKana(out); half == 0 {
				return out
			}
		}
	}
	return s
}

func hasHighPair(raw []byte) bool {
	for i := 1; i < len(raw); i++ {
		if raw[i-1] >= 0x80 && raw[i] >= 0x80 {
			return true
		}
	}
	return false
}

var (
	jpShiftJIS = japanese.ShiftJIS
	jpEUCJP    = japanese.EUCJP
)

// looksGarbled reports replacement characters or a run of three accented Latin-1 symbols,
// which real text in any language almost never contains.
func looksGarbled(s string) bool {
	run := 0
	for _, r := range s {
		if r == '\uFFFD' {
			return true
		}
		if r >= 0x80 && r <= 0xFF {
			if run++; run >= 3 {
				return true
			}
			continue
		}
		run = 0
	}
	return false
}

var artistTitleName = regexp.MustCompile(`^(.{1,60}?)\s+-\s+(.+)$`)

// artistTitleFromFileName splits "Artist - Title" (a leading track number is ignored).
func artistTitleFromFileName(stem string) (artist, title string, ok bool) {
	stem = strings.TrimSpace(trackPrefix.ReplaceAllString(stem, ""))
	m := artistTitleName.FindStringSubmatch(stem)
	if m == nil || looksGarbled(m[1]) || looksGarbled(m[2]) {
		return "", "", false
	}
	artist, title = strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	if artist == "" || title == "" || trackPrefix.MatchString(artist+" ") && len(strings.Fields(artist)) == 1 && strings.Trim(artist, "0123456789") == "" {
		return "", "", false
	}
	return artist, title, true
}
