package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/dhowden/tag"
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
		mi.artist = usableTag(rt.albumArtist)
		if mi.artist == "" {
			mi.artist = usableTag(rt.artist)
		}
		mi.album = usableTag(rt.album)
		mi.title = usableTag(rt.title)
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
	if mi.year > 0 {
		album = fmt.Sprintf("%s (%d)", album, mi.year)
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

// usableTag trims a tag value and drops it when it looks like text decoded with the wrong
// character set (old Chinese or Japanese tags read as Latin-1): the file and folder names are
// then a better source.
func usableTag(s string) string {
	s = strings.TrimSpace(s)
	if looksGarbled(s) {
		return ""
	}
	return s
}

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
