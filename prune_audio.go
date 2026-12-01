package main

// --audio-match for prune-sources: an MP3 whose tags were rewritten (fix-music-tags) no
// longer has the manifest hash of the original, yet its audio is unchanged. For such files
// (verdict "not in library" or "not in backup") the audio data, without the ID3v2 tag in
// front and the ID3v1 tag at the end, is compared instead. Only the MP3s that could match
// are read: library files are first narrowed down by the length of their audio.

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const minAudioBytes = 4096 // shorter than this is not a song worth trusting a match on

// audioSpan returns the byte range [start,end) of an MP3 that is audio: after an ID3v2 tag
// (and its v2.4 footer) and before an ID3v1 tag.
func audioSpan(f *os.File, size int64) (start, end int64, ok bool) {
	end = size
	head := make([]byte, 10)
	if n, _ := f.ReadAt(head, 0); n == 10 && string(head[:3]) == "ID3" && head[3] >= 2 && head[3] <= 4 {
		start = 10 + int64(tagSize(head[6:10]))
		if head[3] == 4 && head[5]&0x10 != 0 {
			start += 10
		}
	}
	if end-128 > start {
		tail := make([]byte, 3)
		if n, _ := f.ReadAt(tail, end-128); n == 3 && string(tail) == "TAG" {
			end -= 128
		}
	}
	if start >= end || end-start < minAudioBytes {
		return 0, 0, false
	}
	return start, end, true
}

// audioHash is the SHA-256 of the audio part of an MP3, with its length.
func audioHash(path string) (hash string, length int64, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return "", 0, false
	}
	start, end, ok := audioSpan(f, st.Size())
	if !ok {
		return "", 0, false
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, start, end-start)); err != nil {
		return "", 0, false
	}
	return hex.EncodeToString(h.Sum(nil)), end - start, true
}

func audioLength(path string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return 0, false
	}
	start, end, ok := audioSpan(f, st.Size())
	return end - start, ok
}

// audioIndex lists the MP3s under some folders by the length of their audio.
type audioIndex struct {
	byLen  map[int64][]string
	hashes map[string]string // memo: path -> audio hash
	files  int
}

func buildAudioIndex(roots ...string) *audioIndex {
	idx := &audioIndex{byLen: map[int64][]string{}, hashes: map[string]string{}}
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
			if !strings.EqualFold(filepath.Ext(path), ".mp3") || shouldSkipFile(path) || noiseFile(d.Name()) {
				return nil
			}
			if n, ok := audioLength(path); ok {
				idx.byLen[n] = append(idx.byLen[n], path)
				idx.files++
			}
			return nil
		})
	}
	return idx
}

// find returns an MP3 in the index with the same audio as the given hash and length.
func (a *audioIndex) find(hash string, length int64) string {
	for _, c := range a.byLen[length] {
		h, ok := a.hashes[c]
		if !ok {
			h, _, _ = audioHash(c)
			a.hashes[c] = h
		}
		if h != "" && h == hash {
			return c
		}
	}
	return ""
}

// audioMatchItems re-checks MP3s that the manifest could not match: when the audio is
// the same as an MP3 in the library (and in a backup), the file is safe after all.
func audioMatchItems(items []*pruneItem, opts pruneOptions) (matched int) {
	var cand []*pruneItem
	for _, it := range items {
		if (it.verdict == pruneNoLibrary || it.verdict == pruneNoBackup) && strings.EqualFold(filepath.Ext(it.path), ".mp3") {
			cand = append(cand, it)
		}
	}
	if len(cand) == 0 {
		return 0
	}
	lib := buildAudioIndex(opts.library)
	bak := buildAudioIndex(opts.backups...)
	for _, it := range cand {
		hash, length, ok := audioHash(it.path)
		if !ok {
			continue
		}
		libCopy := it.libCopy
		if it.verdict == pruneNoLibrary {
			libCopy = lib.find(hash, length)
		}
		if libCopy == "" {
			continue
		}
		bakCopy := bak.find(hash, length)
		if bakCopy == "" {
			it.verdict = pruneNoBackup
			it.libCopy = libCopy
			continue
		}
		it.libCopy, it.bakCopy = libCopy, bakCopy
		it.audioOnly = true
		it.verdict = pruneSafe
		matched++
	}
	return matched
}
