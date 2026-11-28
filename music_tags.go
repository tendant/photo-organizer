package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Tag readers for the two formats the tag library does not know: APEv2 (.ape) and ASF (.wma).
// Both only read; a malformed file simply gives no tags, and the song falls back to its names.

// rawTags is what a reader found, before it is checked and merged into a musicInfo.
type rawTags struct {
	artist, albumArtist, album, title string
	year, track, disc, discs          int
}

// leadingInt reads the number at the start of "7", "07/12" or "2014-05-01".
func leadingInt(s string) int {
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	n, _ := strconv.Atoi(s[:end])
	return n
}

// trackAndTotal reads "7/12" into 7 and 12.
func trackAndTotal(s string) (int, int) {
	n, rest, _ := strings.Cut(s, "/")
	return leadingInt(n), leadingInt(rest)
}

// ---- APEv2: a footer at the end of the file (before an optional 128-byte ID3v1 tag) ----

const apeFooterLen = 32

func readAPETags(path string) (rawTags, bool) {
	f, err := os.Open(path)
	if err != nil {
		return rawTags{}, false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return rawTags{}, false
	}
	for _, back := range []int64{apeFooterLen, apeFooterLen + 128} { // with or without ID3v1
		if size < back {
			continue
		}
		footer := make([]byte, apeFooterLen)
		if _, err := f.ReadAt(footer, size-back); err != nil || string(footer[:8]) != "APETAGEX" {
			continue
		}
		tagSize := int64(binary.LittleEndian.Uint32(footer[12:16])) // items plus footer
		count := int(binary.LittleEndian.Uint32(footer[16:20]))
		if tagSize < apeFooterLen || tagSize > 4<<20 || tagSize > size-(back-apeFooterLen) {
			return rawTags{}, false
		}
		items := make([]byte, tagSize-apeFooterLen)
		if _, err := f.ReadAt(items, size-back+apeFooterLen-tagSize); err != nil {
			return rawTags{}, false
		}
		return parseAPEItems(items, count), true
	}
	return rawTags{}, false
}

func parseAPEItems(b []byte, count int) rawTags {
	var t rawTags
	for i := 0; i < count && len(b) >= 8; i++ {
		vlen := int(binary.LittleEndian.Uint32(b[0:4]))
		flags := binary.LittleEndian.Uint32(b[4:8])
		b = b[8:]
		nul := bytes.IndexByte(b, 0)
		if nul < 0 || vlen < 0 || nul+1+vlen > len(b) {
			break
		}
		key := strings.ToLower(string(b[:nul]))
		val := string(b[nul+1 : nul+1+vlen])
		b = b[nul+1+vlen:]
		if flags&6 != 0 { // binary item (cover art)
			continue
		}
		val = strings.TrimSpace(strings.SplitN(val, "\x00", 2)[0])
		switch key {
		case "artist":
			t.artist = val
		case "album artist", "albumartist":
			t.albumArtist = val
		case "album":
			t.album = val
		case "title":
			t.title = val
		case "year", "date":
			t.year = leadingInt(val)
		case "track":
			t.track, _ = trackAndTotal(val)
		case "disc", "discnumber":
			t.disc, t.discs = trackAndTotal(val)
		}
	}
	return t
}

// ---- ASF / WMA: objects inside the header object ----

var (
	asfHeaderGUID  = []byte{0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	asfContentGUID = []byte{0x33, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	asfExtendGUID  = []byte{0x40, 0xA4, 0xD0, 0xD2, 0x07, 0xE3, 0xD2, 0x11, 0x97, 0xF0, 0x00, 0xA0, 0xC9, 0x5E, 0xA8, 0x50}
)

func readASFTags(path string) (rawTags, bool) {
	f, err := os.Open(path)
	if err != nil {
		return rawTags{}, false
	}
	defer f.Close()
	head := make([]byte, 30)
	if _, err := io.ReadFull(f, head); err != nil || !bytes.Equal(head[:16], asfHeaderGUID) {
		return rawTags{}, false
	}
	size := binary.LittleEndian.Uint64(head[16:24])
	if size < 30 || size > 16<<20 {
		return rawTags{}, false
	}
	body := make([]byte, size-30)
	if _, err := io.ReadFull(f, body); err != nil {
		return rawTags{}, false
	}
	return parseASFObjects(body), true
}

func parseASFObjects(b []byte) rawTags {
	var t rawTags
	for len(b) >= 24 {
		osize := binary.LittleEndian.Uint64(b[16:24])
		if osize < 24 || osize > uint64(len(b)) {
			break
		}
		obj := b[24:osize]
		switch {
		case bytes.Equal(b[:16], asfContentGUID):
			parseASFContent(obj, &t)
		case bytes.Equal(b[:16], asfExtendGUID):
			parseASFExtended(obj, &t)
		}
		b = b[osize:]
	}
	return t
}

// parseASFContent reads title and author (the artist) from the content description object.
func parseASFContent(b []byte, t *rawTags) {
	if len(b) < 10 {
		return
	}
	var n [5]int
	for i := range n {
		n[i] = int(binary.LittleEndian.Uint16(b[i*2:]))
	}
	b = b[10:]
	field := func(i int) string {
		if n[i] > len(b) {
			b = nil
			return ""
		}
		s := utf16String(b[:n[i]])
		b = b[n[i]:]
		return s
	}
	t.title = field(0)
	t.artist = field(1)
}

// parseASFExtended reads the WM/... descriptors (album, album artist, year, track).
func parseASFExtended(b []byte, t *rawTags) {
	if len(b) < 2 {
		return
	}
	count := int(binary.LittleEndian.Uint16(b))
	b = b[2:]
	for i := 0; i < count && len(b) >= 2; i++ {
		nlen := int(binary.LittleEndian.Uint16(b))
		if len(b) < 2+nlen+4 {
			return
		}
		name := utf16String(b[2 : 2+nlen])
		typ := binary.LittleEndian.Uint16(b[2+nlen:])
		vlen := int(binary.LittleEndian.Uint16(b[2+nlen+2:]))
		b = b[2+nlen+4:]
		if vlen > len(b) {
			return
		}
		raw := b[:vlen]
		b = b[vlen:]
		val := ""
		switch typ {
		case 0: // unicode string
			val = utf16String(raw)
		case 3: // DWORD
			if len(raw) >= 4 {
				val = strconv.Itoa(int(binary.LittleEndian.Uint32(raw)))
			}
		case 5: // WORD
			if len(raw) >= 2 {
				val = strconv.Itoa(int(binary.LittleEndian.Uint16(raw)))
			}
		default:
			continue
		}
		switch name {
		case "WM/AlbumTitle":
			t.album = val
		case "WM/AlbumArtist":
			t.albumArtist = val
		case "WM/Year":
			t.year = leadingInt(val)
		case "WM/TrackNumber":
			t.track, _ = trackAndTotal(val)
		case "WM/Track": // zero-based in old files
			if t.track == 0 {
				t.track = leadingInt(val) + 1
			}
		case "WM/PartOfSet":
			t.disc, t.discs = trackAndTotal(val)
		}
	}
}

// utf16String decodes little-endian UTF-16 and drops the trailing NULs.
func utf16String(b []byte) string {
	u := make([]uint16, 0, len(b)/2)
	for i := 0; i+1 < len(b); i += 2 {
		u = append(u, binary.LittleEndian.Uint16(b[i:]))
	}
	return strings.TrimSpace(strings.TrimRight(string(utf16.Decode(u)), "\x00"))
}
