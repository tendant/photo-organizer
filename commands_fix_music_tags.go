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
	fmt.Fprintf(os.Stderr, "  - Only ID3v2.3/2.4 frames are touched; ID3v1-only files and other formats are\n")
	fmt.Fprintf(os.Stderr, "    reported, not changed. Text that is still unreadable after recovery is left alone.\n")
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
	id3v1Only  bool   // no ID3v2 tag, but a non-ASCII ID3v1 tag that players may show garbled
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
		fmt.Fprintf(os.Stderr, "  ID3v1-only files with non-ASCII text (not changed): %s\n", formatCount(v1))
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
		o.id3v1Only = id3v1HasHighBytes(f)
		return o
	}
	size := syncsafe(head[6:10])
	if size > 64<<20 {
		o.skipReason = "implausible tag size"
		return o
	}
	tag := make([]byte, 10+size)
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

// id3v1HasHighBytes reports a 128-byte ID3v1 tag at the end holding non-ASCII text.
func id3v1HasHighBytes(f *os.File) bool {
	st, err := f.Stat()
	if err != nil || st.Size() < 128 {
		return false
	}
	t := make([]byte, 128)
	if _, err := f.ReadAt(t, st.Size()-128); err != nil || string(t[:3]) != "TAG" {
		return false
	}
	for _, b := range t[3:93] { // title, artist, album
		if b >= 0x80 {
			return true
		}
	}
	return false
}

func syncsafe(b []byte) int {
	return int(b[0]&0x7f)<<21 | int(b[1]&0x7f)<<14 | int(b[2]&0x7f)<<7 | int(b[3]&0x7f)
}

func putSyncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

// fixID3v2Tag returns the tag with its mislabelled text frames re-encoded, the changes made, the
// number of frames that stay unreadable, and a reason when the tag layout is not handled. The
// returned tag is nil when nothing changes.
func fixID3v2Tag(tag []byte, jp bool) (out []byte, changes []tagChange, unreadable int, reason string) {
	if len(tag) < 10 || string(tag[:3]) != "ID3" {
		return nil, nil, 0, "no ID3v2 tag"
	}
	major, flags := tag[3], tag[5]
	if major != 3 && major != 4 {
		return nil, nil, 0, fmt.Sprintf("ID3v2.%d", major)
	}
	if flags&0xF0 != 0 { // unsynchronisation, extended header, experimental, footer
		return nil, nil, 0, "unsynchronised or extended tag"
	}
	body := tag[10:]
	var frames []byte
	pos := 0
	for pos+10 <= len(body) && body[pos] != 0 {
		id := string(body[pos : pos+4])
		var size int
		if major == 4 {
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
		plainFlags := body[pos+8] == 0 && body[pos+9] == 0
		if id[0] == 'T' && id != "TXXX" && plainFlags && len(fbody) >= 2 && fbody[0] == 0 {
			text := bytes.TrimRight(fbody[1:], "\x00")
			if bytes.IndexByte(text, 0) < 0 && hasHighByte(text) {
				view := latin1String(text)
				rec := recoverLegacyText(view, jp)
				switch {
				case rec != view && !looksGarbled(rec):
					changes = append(changes, tagChange{frame: id, before: view, after: rec})
					raw = reencodeTextFrame(major, id, rec)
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
	pad := len(body) - len(frames)
	if pad < 0 {
		pad = 0 // the tag grows; the audio moves
	}
	out = append(out, tag[:6]...)
	out = append(out, putSyncsafe(len(frames)+pad)...)
	out = append(out, frames...)
	out = append(out, make([]byte, pad)...)
	return out, changes, unreadable, ""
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
	cur := make([]byte, len(o.oldTag))
	if _, err := io.ReadFull(src, cur); err != nil || !bytes.Equal(cur, o.oldTag) {
		return errors.New("the tag changed since the preview; not touching it")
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
