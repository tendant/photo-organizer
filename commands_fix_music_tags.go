package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
)

// fix-music-tags repairs MP3 files whose ID3v2 text frames are GBK or Shift-JIS bytes labelled
// ISO-8859-1. Players such as Navidrome show the stored text, so "许巍" appears as "ÐíÎ¡".
// organize only used the recovered text to choose folders; this command rewrites the frames
// themselves as proper Unicode (UTF-16 for ID3v2.3, UTF-8 for ID3v2.4) with the same recovery
// as organize. Only text frames that change are rewritten; the audio is copied untouched.

type fixTagsOptions struct {
	folders  []string
	apply    bool
	report   string
	progress progressMode
}

func parseFixTagsArgs(args []string) (fixTagsOptions, error) {
	opts := fixTagsOptions{progress: progressAuto}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--apply":
			opts.apply = true
		case "--report":
			if i+1 >= len(args) {
				return opts, errors.New("--report needs a file name")
			}
			opts.report = args[i+1]
			i++
		case "--no-progress":
			opts.progress = progressOff
		case "--progress":
			opts.progress = progressOn
		default:
			if strings.HasPrefix(args[i], "--") {
				return opts, fmt.Errorf("unknown flag %s", args[i])
			}
			opts.folders = append(opts.folders, args[i])
		}
	}
	if len(opts.folders) == 0 {
		return opts, errors.New("give at least one music folder")
	}
	return opts, nil
}

func printFixTagsUsage() {
	fmt.Fprintf(os.Stderr, "\n🎼  FIX MUSIC TAGS\n\n")
	fmt.Fprintf(os.Stderr, "Usage: photo-organizer fix-music-tags <folder>... [--apply] [--report FILE]\n\n")
	fmt.Fprintf(os.Stderr, "Old MP3 tags are often GBK or Shift-JIS text labelled ISO-8859-1, so players show\n")
	fmt.Fprintf(os.Stderr, "\"ÐíÎ¡\" instead of \"许巍\". This rewrites those ID3v2 text frames as Unicode, using the\n")
	fmt.Fprintf(os.Stderr, "same recovery as 'organize --type music' (Chinese first, then Japanese). The audio is\n")
	fmt.Fprintf(os.Stderr, "copied unchanged; a file is replaced only after the new copy is complete.\n\n")
	fmt.Fprintf(os.Stderr, "  - Preview by default: lists what would change and writes nothing.\n")
	fmt.Fprintf(os.Stderr, "  - Run it on the music LIBRARY, not on your only copy: the files change, so their\n")
	fmt.Fprintf(os.Stderr, "    hashes change. Rescan the folder and sync the backup afterwards.\n")
	fmt.Fprintf(os.Stderr, "  - ID3v2.2 tags become ID3v2.3, and a file with only an ID3v1 tag gets an ID3v2 tag\n")
	fmt.Fprintf(os.Stderr, "    built from it. Text that is still unreadable after recovery is left alone.\n")
}

// tagChange is one text frame that was (or would be) rewritten.
type tagChange struct {
	frame         string
	before, after string
}

// fixOutcome is what happened to one file.
type fixOutcome struct {
	path       string
	changes    []tagChange
	unreadable int    // frames still garbled after recovery
	skipReason string // why the file was not looked at (unsupported tag layout)
	id3v1Only  bool   // no ID3v2 tag, and a non-ASCII ID3v1 tag we could not recover
	v1         bool   // the new tag is built from the ID3v1 tag and goes in front of the audio
	err        error
	oldTag     []byte // the tag as read in the preview
	newTag     []byte // the replacement tag (header + frames + padding)
}

func runFixMusicTags(args []string) error {
	opts, err := parseFixTagsArgs(args)
	if err != nil {
		printFixTagsUsage()
		return err
	}
	var roots []string
	for _, f := range opts.folders {
		abs, err := resolveExistingFolder(f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: folder not found: %s\n", f)
			return errFailed
		}
		roots = append(roots, abs)
	}

	var outcomes []*fixOutcome
	scanned := 0
	for _, root := range roots {
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != root && isJunkDir(d.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.ToLower(filepath.Ext(path)) != ".mp3" || strings.HasPrefix(d.Name(), organizeTmpPrefix) {
				return nil
			}
			scanned++
			if o := inspectMP3(path); o.err != nil || o.skipReason != "" || o.id3v1Only || len(o.changes) > 0 || o.unreadable > 0 {
				outcomes = append(outcomes, o)
			}
			return nil
		})
	}
	sort.Slice(outcomes, func(i, j int) bool { return outcomes[i].path < outcomes[j].path })

	files, frames, unreadable, v1, skipped, failed := 0, 0, 0, 0, map[string]int{}, 0
	var toFix []*fixOutcome
	for _, o := range outcomes {
		switch {
		case o.err != nil:
			failed++
		case o.skipReason != "":
			skipped[o.skipReason]++
		case len(o.changes) > 0:
			files++
			frames += len(o.changes)
			toFix = append(toFix, o)
		}
		unreadable += o.unreadable
		if o.id3v1Only {
			v1++
		}
	}

	fmt.Fprintf(os.Stderr, "\nLooked at %s MP3 files.\n", formatCount(scanned))
	fmt.Fprintf(os.Stderr, "  Tags to repair: %s files (%s text frames)\n", formatCount(files), formatCount(frames))
	if unreadable > 0 {
		fmt.Fprintf(os.Stderr, "  Still unreadable after recovery (left as is): %s frames\n", formatCount(unreadable))
	}
	if v1 > 0 {
		fmt.Fprintf(os.Stderr, "  ID3v1-only files with non-ASCII text we could not recover (not changed): %s\n", formatCount(v1))
	}
	for reason, n := range skipped {
		fmt.Fprintf(os.Stderr, "  Not handled (%s): %s files\n", reason, formatCount(n))
	}
	if failed > 0 {
		fmt.Fprintf(os.Stderr, "  Could not read: %s files, e.g. %v\n", formatCount(failed), firstFixError(outcomes))
	}
	for i, o := range toFix {
		if i == 8 {
			break
		}
		rel := o.path
		for _, r := range roots {
			if pathWithin(o.path, r) {
				rel, _ = filepath.Rel(r, o.path)
			}
		}
		fmt.Fprintf(os.Stderr, "\n  %s\n", rel)
		for _, c := range o.changes {
			fmt.Fprintf(os.Stderr, "    %s: %s  ->  %s\n", c.frame, c.before, c.after)
		}
	}
	if opts.report != "" {
		if err := writeFixReport(opts.report, toFix); err != nil {
			fmt.Fprintf(os.Stderr, "Error: write report: %v\n", err)
			return errFailed
		}
		fmt.Fprintf(os.Stderr, "\nReport written to %s\n", opts.report)
	}
	if !opts.apply {
		if files > 0 {
			fmt.Fprintf(os.Stderr, "\nPreview only. Nothing was changed. Re-run with --apply to repair these tags.\n")
		}
		return nil
	}
	if files == 0 {
		return nil
	}

	// Ctrl-C (or SIGTERM) stops cleanly: the file being written is discarded, the ones already
	// repaired stay repaired, and running the same command again continues.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fixed, errs := 0, 0
	for _, o := range toFix {
		if ctx.Err() != nil {
			fmt.Fprintf(os.Stderr, "\nInterrupted after repairing %s of %s files. Run the same command again to continue.\n",
				formatCount(fixed), formatCount(len(toFix)))
			return errFailed
		}
		if err := rewriteMP3Tag(ctx, o); err != nil {
			if ctx.Err() != nil {
				continue // reported on the next turn of the loop
			}
			errs++
			fmt.Fprintf(os.Stderr, "  could not repair %s: %v\n", o.path, err)
			continue
		}
		fixed++
	}
	fmt.Fprintf(os.Stderr, "\nRepaired the tags of %s files", formatCount(fixed))
	if errs > 0 {
		fmt.Fprintf(os.Stderr, "; %s could not be repaired and were left unchanged", formatCount(errs))
	}
	fmt.Fprintf(os.Stderr, ".\nThe files changed: rescan the folder ('photo-organizer scan <folder> --force-prune'), sync the backup,\n"+
		"and let your player rescan.\n")
	if errs > 0 {
		return errFailed
	}
	return nil
}

func firstFixError(os []*fixOutcome) error {
	for _, o := range os {
		if o.err != nil {
			return o.err
		}
	}
	return nil
}

func writeFixReport(path string, fixes []*fixOutcome) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	w.Write([]string{"path", "frame", "before", "after"})
	for _, o := range fixes {
		for _, c := range o.changes {
			w.Write([]string{o.path, c.frame, c.before, c.after})
		}
	}
	w.Flush()
	return w.Error()
}

// inspectMP3 reads only the start of the file and works out the tag repair (nothing is written).
func inspectMP3(path string) *fixOutcome {
	o := &fixOutcome{path: path}
	f, err := os.Open(path)
	if err != nil {
		o.err = err
		return o
	}
	defer f.Close()
	head := make([]byte, 10)
	if _, err := io.ReadFull(f, head); err != nil {
		o.err = err
		return o
	}
	if string(head[:3]) != "ID3" {
		inspectID3v1(f, o)
		return o
	}
	size := tagSize(head[6:10])
	if size > 64<<20 {
		o.skipReason = "implausible tag size"
		return o
	}
	total := 10 + size
	if head[3] == 4 && head[5]&0x10 != 0 {
		total += 10 // footer
	}
	tag := make([]byte, total)
	copy(tag, head)
	if _, err := io.ReadFull(f, tag[10:]); err != nil {
		o.err = err
		return o
	}
	jp := false
	for _, r := range filepath.Base(filepath.Dir(path)) + filepath.Base(path) {
		if isKana(r) {
			jp = true
			break
		}
	}
	newTag, changes, unreadable, reason := fixID3v2Tag(tag, jp)
	o.changes, o.unreadable, o.skipReason = changes, unreadable, reason
	if len(changes) > 0 {
		o.oldTag, o.newTag = tag, newTag
	}
	return o
}

// inspectID3v1 handles a file with no ID3v2 tag: a non-ASCII ID3v1 tag gets an ID3v2 tag built
// from it (the new tag goes in front of the audio; oldTag stays empty).
func inspectID3v1(f *os.File, o *fixOutcome) {
	st, err := f.Stat()
	if err != nil || st.Size() < 128 {
		return
	}
	t := make([]byte, 128)
	if _, err := f.ReadAt(t, st.Size()-128); err != nil || string(t[:3]) != "TAG" || !hasHighByte(t[3:93]) {
		return
	}
	jp := false
	for _, r := range filepath.Base(filepath.Dir(o.path)) + filepath.Base(o.path) {
		if isKana(r) {
			jp = true
			break
		}
	}
	newTag, changes, unreadable := fixID3v1(t, jp)
	o.unreadable = unreadable
	if len(changes) == 0 {
		o.id3v1Only = true // non-ASCII, but nothing we can recover
		return
	}
	o.changes, o.newTag, o.v1 = changes, newTag, true
}

func syncsafe(b []byte) int {
	return int(b[0]&0x7f)<<21 | int(b[1]&0x7f)<<14 | int(b[2]&0x7f)<<7 | int(b[3]&0x7f)
}

// tagSize reads the ID3v2 header size. It is syncsafe, but some writers store a plain big-endian
// number; a byte with the high bit set shows which one it is.
func tagSize(b []byte) int {
	if (b[0]|b[1]|b[2]|b[3])&0x80 != 0 {
		return int(b[0])<<24 | int(b[1])<<16 | int(b[2])<<8 | int(b[3])
	}
	return syncsafe(b)
}

func putSyncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// fixID3v2Tag returns the tag with its mislabelled text frames re-encoded, the changes made, the
// number of frames that stay unreadable, and a reason when the tag layout is not handled. The
// returned tag is nil when nothing changes. Old ID3v2.2 tags are rewritten as ID3v2.3, and
// unsynchronised or extended-header tags come back plain, because the rewrite replaces the
// whole tag.
func fixID3v2Tag(tag []byte, jp bool) (out []byte, changes []tagChange, unreadable int, reason string) {
	if len(tag) < 10 || string(tag[:3]) != "ID3" {
		return nil, nil, 0, "no ID3v2 tag"
	}
	major, flags := tag[3], tag[5]
	if major < 2 || major > 4 {
		return nil, nil, 0, fmt.Sprintf("ID3v2.%d", major)
	}
	size := tagSize(tag[6:10])
	if len(tag) < 10+size {
		return nil, nil, 0, "damaged tag"
	}
	body := tag[10 : 10+size]
	origLen := len(body)
	unsync4 := false
	if flags&0x80 != 0 {
		if major == 4 {
			unsync4 = true // each frame is unsynchronised on its own; undone frame by frame below
		} else {
			body = deunsync(body)
		}
	}
	outMajor := major
	switch major {
	case 2:
		if flags&0x40 != 0 {
			return nil, nil, 0, "compressed ID3v2.2 tag"
		}
		var why string
		if body, why = convertV22Frames(body); why != "" {
			return nil, nil, 0, why
		}
		outMajor = 3
	default:
		if flags&0x20 != 0 {
			return nil, nil, 0, "experimental ID3v2 tag"
		}
		if flags&0x40 != 0 { // extended header: dropped by the rewrite
			skip := 0
			if len(body) >= 4 {
				if major == 4 {
					skip = syncsafe(body[:4])
				} else {
					skip = 4 + int(body[0])<<24 + int(body[1])<<16 + int(body[2])<<8 + int(body[3])
				}
			}
			if skip < 4 || skip > len(body) {
				return nil, nil, 0, "damaged extended header"
			}
			body = body[skip:]
		}
	}
	var frames []byte
	pos := 0
	for pos+10 <= len(body) && body[pos] != 0 && body[pos] != 0xFF { // 0xFF bytes are padding in some tags
		id := string(body[pos : pos+4])
		var size int
		if outMajor == 4 {
			size = syncsafe(body[pos+4 : pos+8])
		} else {
			size = int(body[pos+4])<<24 | int(body[pos+5])<<16 | int(body[pos+6])<<8 | int(body[pos+7])
		}
		end := pos + 10 + size
		if size < 0 || end > len(body) {
			return nil, nil, 0, "damaged frame"
		}
		raw := body[pos:end]
		fbody := body[pos+10 : end]
		if unsync4 {
			fbody = deunsync(fbody)
			raw = append(append(append([]byte(id), putSyncsafe(len(fbody))...), body[pos+8], body[pos+9]), fbody...)
		}
		plainFlags := body[pos+8] == 0 && body[pos+9] == 0
		// Encoding 0 is ISO-8859-1; some writers label GBK bytes as UTF-8 (3), which is not valid UTF-8.
		if id[0] == 'T' && id != "TXXX" && plainFlags && len(fbody) >= 2 && (fbody[0] == 0 || fbody[0] == 3 && !utf8.Valid(fbody[1:])) {
			text := bytes.TrimRight(fbody[1:], "\x00")
			if bytes.IndexByte(text, 0) < 0 && hasHighByte(text) {
				view := latin1String(text)
				rec := recoverLegacyText(view, jp)
				switch {
				case rec != view && !looksGarbled(rec):
					changes = append(changes, tagChange{frame: id, before: view, after: rec})
					raw = reencodeTextFrame(outMajor, id, rec)
				case looksGarbled(view):
					unreadable++
				}
			}
		}
		frames = append(frames, raw...)
		pos = end
	}
	if len(changes) == 0 {
		return nil, nil, unreadable, ""
	}
	pad := origLen - len(frames)
	if pad < 0 {
		pad = 0 // the tag grows; the audio moves
	}
	return buildTagHeader(outMajor, len(frames)+pad, frames, pad), changes, unreadable, ""
}

func buildTagHeader(major byte, size int, frames []byte, pad int) []byte {
	out := []byte{'I', 'D', '3', major, 0, 0}
	out = append(out, putSyncsafe(size)...)
	out = append(out, frames...)
	return append(out, make([]byte, pad)...)
}

// deunsync undoes ID3 unsynchronisation: every 0xFF 0x00 becomes 0xFF.
func deunsync(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		out = append(out, b[i])
		if b[i] == 0xFF && i+1 < len(b) && b[i+1] == 0 {
			i++
		}
	}
	return out
}

// v22Frames maps ID3v2.2 three-letter frame IDs to their ID3v2.3 names.
var v22Frames = map[string]string{
	"TT1": "TIT1", "TT2": "TIT2", "TT3": "TIT3", "TP1": "TPE1", "TP2": "TPE2", "TP3": "TPE3", "TP4": "TPE4",
	"TAL": "TALB", "TRK": "TRCK", "TPA": "TPOS", "TYE": "TYER", "TDA": "TDAT", "TIM": "TIME", "TCO": "TCON",
	"TCM": "TCOM", "TXT": "TEXT", "TLA": "TLAN", "TLE": "TLEN", "TPB": "TPUB", "TCR": "TCOP", "TEN": "TENC",
	"TBP": "TBPM", "TCP": "TCMP", "TKE": "TKEY", "TSS": "TSSE", "TOT": "TOAL", "TOA": "TOPE", "TOL": "TOLY", "TOR": "TORY",
	"TRC": "TSRC", "TFT": "TFLT", "TMT": "TMED", "TRD": "TRDA", "TSI": "TSIZ", "TXX": "TXXX", "TOF": "TOFN",
	"COM": "COMM", "ULT": "USLT", "UFI": "UFID", "POP": "POPM", "CNT": "PCNT", "WXX": "WXXX",
	"WAF": "WOAF", "WAR": "WOAR", "WAS": "WOAS", "WCM": "WCOM", "WCP": "WCOP", "WPB": "WPUB",
}

// convertV22Frames turns ID3v2.2 frames into ID3v2.3 frames. Frames with no ID3v2.3 equivalent
// stop the conversion, so nothing is dropped silently.
func convertV22Frames(body []byte) ([]byte, string) {
	var out []byte
	pos := 0
	for pos+6 <= len(body) && body[pos] != 0 {
		id := string(body[pos : pos+3])
		size := int(body[pos+3])<<16 | int(body[pos+4])<<8 | int(body[pos+5])
		end := pos + 6 + size
		if end > len(body) {
			return nil, "damaged frame"
		}
		data := body[pos+6 : end]
		pos = end
		var id4 string
		if id == "PIC" {
			// enc, 3-letter image format, picture type, description, data -> enc, MIME type, ...
			if len(data) < 5 {
				return nil, "damaged frame"
			}
			mime := "image/" + strings.ToLower(string(data[1:4]))
			if mime == "image/jpg" {
				mime = "image/jpeg"
			}
			data = append(append(append([]byte{data[0]}, mime...), 0), data[4:]...)
			id4 = "APIC"
		} else if id4 = v22Frames[id]; id4 == "" {
			return nil, "ID3v2.2 frame with no ID3v2.3 equivalent (" + id + ")"
		}
		out = append(out, id4...)
		n := len(data)
		out = append(out, byte(n>>24), byte(n>>16), byte(n>>8), byte(n), 0, 0)
		out = append(out, data...)
	}
	return out, ""
}

// fixID3v1 builds an ID3v2.3 tag from a non-ASCII ID3v1 tag (the last 128 bytes of the file),
// recovering Chinese or Japanese text. The ID3v1 tag stays where it is. Nothing is returned when
// no field changes.
func fixID3v1(t []byte, jp bool) (tag []byte, changes []tagChange, unreadable int) {
	if len(t) != 128 || string(t[:3]) != "TAG" {
		return nil, nil, 0
	}
	field := func(b []byte) []byte {
		if i := bytes.IndexByte(b, 0); i >= 0 {
			b = b[:i]
		}
		return bytes.TrimRight(b, " ")
	}
	var frames []byte
	add := func(id string, raw []byte) {
		if len(raw) == 0 {
			return
		}
		view := latin1String(raw)
		rec := recoverLegacyText(view, jp)
		switch {
		case looksGarbled(rec):
			unreadable++
			return
		case rec != view:
			changes = append(changes, tagChange{frame: id, before: view, after: rec})
		}
		frames = append(frames, reencodeTextFrame(3, id, rec)...)
	}
	add("TIT2", field(t[3:33]))
	add("TPE1", field(t[33:63]))
	add("TALB", field(t[63:93]))
	if len(changes) == 0 {
		return nil, nil, unreadable
	}
	if y := field(t[93:97]); len(y) == 4 && !hasHighByte(y) {
		add("TYER", y)
	}
	if t[125] == 0 && t[126] != 0 { // ID3v1.1 track number
		add("TRCK", []byte(fmt.Sprint(t[126])))
	}
	return buildTagHeader(3, len(frames)+256, frames, 256), changes, unreadable
}

func hasHighByte(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return true
		}
	}
	return false
}

func latin1String(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// reencodeTextFrame builds a text frame holding s as UTF-16 with a byte order mark (ID3v2.3) or
// UTF-8 (ID3v2.4).
func reencodeTextFrame(major byte, id, s string) []byte {
	var body []byte
	if major == 4 {
		body = append([]byte{3}, s...)
	} else {
		body = []byte{1, 0xFF, 0xFE}
		for _, u := range utf16.Encode([]rune(s)) {
			body = append(body, byte(u), byte(u>>8))
		}
	}
	frame := []byte(id)
	if major == 4 {
		frame = append(frame, putSyncsafe(len(body))...)
	} else {
		n := len(body)
		frame = append(frame, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	frame = append(frame, 0, 0)
	return append(frame, body...)
}

// rewriteMP3Tag replaces the file with the new tag followed by the original audio, through a
// temporary file in the same folder, keeping the permissions. The modified time becomes now, as
// with any tag editor, so a player's next scan notices the change.
func rewriteMP3Tag(ctx context.Context, o *fixOutcome) error {
	src, err := os.Open(o.path)
	if err != nil {
		return err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return err
	}
	// The tag must still be the one we planned from.
	if o.v1 {
		head := make([]byte, 3)
		if _, err := io.ReadFull(src, head); err != nil || string(head) == "ID3" {
			return errors.New("the file changed since the preview; not touching it")
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
	} else {
		cur := make([]byte, len(o.oldTag))
		if _, err := io.ReadFull(src, cur); err != nil || !bytes.Equal(cur, o.oldTag) {
			return errors.New("the tag changed since the preview; not touching it")
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(o.path), organizeTmpPrefix+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func(e error) error {
		tmp.Close()
		os.Remove(tmpName)
		return e
	}
	if _, err := tmp.Write(o.newTag); err != nil {
		return cleanup(err)
	}
	if _, err := io.Copy(tmp, &ctxReader{ctx: ctx, r: src}); err != nil { // the audio, from just after the old tag
		return cleanup(err)
	}
	if err := tmp.Sync(); err != nil {
		return cleanup(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, st.Mode().Perm()); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, o.path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

// ctxReader stops a long copy when the context is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
