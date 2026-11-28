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
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ============================================================================
// ORGANIZE COMMAND - Build a date-sorted library from scattered folders
// ============================================================================
//
// organize COPIES photos into a new library laid out as YYYY/YYYY-MM-DD/. The
// source folders are only ever opened for reading: nothing in them is moved,
// renamed, touched or deleted. Run it as often as you like — files whose
// content is already in the library are skipped, so repeated runs converge and
// an interrupted run simply continues where it stopped.
//
// It is a dry run unless --apply is given.

const (
	organizeLogDir    = "_organize"
	organizeTmpPrefix = ".organize-tmp-"
	undatedFolder     = "undated"
)

type organizeOptions struct {
	sources    []string
	dest       string
	apply      bool
	byMonth    bool
	byFolder   bool // --layout folder: one dated folder per source folder
	move       bool // --move: rename files into the library when on the same filesystem
	progress   progressMode
	jobs       int
	verify     verifyMode
	videoTZ    *time.Location // nil: video times are used as written (UTC)
	videoTZSet bool           // --video-tz was given (rejected with --plan)
	savePlan   string         // --save-plan: write the previewed plan to this file
	planFile   string         // --plan: apply a plan saved earlier instead of scanning
	kind       mediaKind      // --type: which kind of media this run handles
	kindSet    bool           // --type was given (rejected with --plan)
	checkFiles bool           // --check-files: with --plan, look at the real files instead of the manifests
}

// mediaKind says which files a run handles. Every file group is exactly one of
// photo, video or other, so a photo run and a video run never overlap and never
// miss anything between them.
type mediaKind int

const (
	kindAll   mediaKind = iota // everything organize understands (default)
	kindPhoto                  // groups that contain a photo (RAW+JPG, Live Photo pairs stay whole)
	kindVideo                  // groups with video and no photo
	kindMusic                  // groups of songs (no photo or video), filed by artist and album
)

func (k mediaKind) String() string {
	switch k {
	case kindPhoto:
		return "photo"
	case kindVideo:
		return "video"
	case kindMusic:
		return "music"
	}
	return "all"
}

// groupKind classifies one same-name group. A group holding any photo is a photo
// group, so a Live Photo's .mov travels with its .heic; a group of only videos
// (and their .lrf/.thm sidecars) is a video group; anything else (audio) is
// "other" and only handled by --type all.
func groupKind(files []sourceFile) mediaKind {
	video, music := false, false
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f.path))
		if photoExts[ext] {
			return kindPhoto
		}
		if videoExts[ext] {
			video = true
		}
		if isMusicExt(ext) {
			music = true
		}
	}
	if video {
		return kindVideo
	}
	if music {
		return kindMusic
	}
	return kindAll
}

// plannedCopy is one file that will be copied into the library.
type plannedCopy struct {
	src     string
	dst     string
	size    int64
	hash    string
	mtime   int64 // source modified time (UnixNano); the copy keeps it
	date    time.Time
	hasDate bool
}

// organizePlan is everything a dry run reports and an apply run executes.
type organizePlan struct {
	move             bool           // --move: same-filesystem files are renamed, not copied
	moveBytes        int64          // part of copyBytes that --move would rename (needs no space)
	movableBytes     int64          // part of copyBytes on the library's filesystem (a --move would rename it)
	unwritable       map[string]int // --move: source folders we cannot rename out of -> files in them
	failCauses       map[string]int // apply: failed files by cause (see failureCause)
	copies           []plannedCopy
	copyBytes        int64
	duplicates       int // content already in the library or earlier in this run
	duplicateBytes   int64
	orphanSidecars   int // .xmp/.aae/... with no photo or video to attach to
	emptySkipped     int
	conflictSidecars []string       // sidecar differs from the one already beside its photo
	skippedTypes     map[string]int // non-media extensions left behind
	junkDirs         map[string]int // system/thumbnail folders skipped
	unreadable       []string
	undated          int
	byFolder         map[string]int // top-level year folder -> files
	freeBytes        uint64
	freeKnown        bool
	hs               *hashStore
	sampledDups      int                // large duplicates confirmed by sampling rather than every byte
	hashOnlyDups     int                // duplicates matched by size + scan hash, nothing read (--verify hash)
	dateCacheHits    int                // dates remembered from an earlier run instead of read from the file
	manifestHashes   int                // source hashes taken from fresh manifests instead of reading the file
	staleTmp         []string           // temp files left by an interrupted earlier run
	dateSources      map[dateSource]int // how each copied photo/video was dated
	mtimeExamples    []string           // a few files dated only by modified time
	jan1             map[string]int     // EXIF dates that fall on January 1st
	videoZone        *time.Location     // --video-tz in effect (nil: as written)
	videoShifted     int                // copied videos filed under a different day because of it
	untaggedMusic    int                // --type music: songs filed by folder and file name, not by tags
	coverArt         int                // --type music: artwork files that follow their album
	coverSkipped     int                // artwork left behind because its folder holds several albums
	kind             mediaKind          // --type in effect
	otherKindFiles   int                // files left for the other --type run
}

func parseOrganizeArgs(args []string) (organizeOptions, error) {
	opts := organizeOptions{progress: progressAuto, jobs: 4, verify: verifyHash}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dest":
			if i+1 >= len(args) {
				return opts, errors.New("--dest needs a folder")
			}
			opts.dest = args[i+1]
			i++
		case "--apply":
			opts.apply = true
		case "--move":
			opts.move = true
		case "--layout":
			if i+1 >= len(args) {
				return opts, errors.New("--layout needs 'day', 'month' or 'folder'")
			}
			switch args[i+1] {
			case "day":
				opts.byMonth, opts.byFolder = false, false
			case "month":
				opts.byMonth, opts.byFolder = true, false
			case "folder":
				opts.byMonth, opts.byFolder = false, true
			default:
				return opts, fmt.Errorf("unknown layout %q (use 'day', 'month' or 'folder')", args[i+1])
			}
			i++
		case "--jobs":
			if i+1 >= len(args) {
				return opts, errors.New("--jobs needs a number")
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 || n > 64 {
				return opts, fmt.Errorf("--jobs must be between 1 and 64, got %q", args[i+1])
			}
			opts.jobs = n
			i++
		case "--verify":
			if i+1 >= len(args) {
				return opts, errors.New("--verify needs 'hash', 'auto', 'full' or 'quick'")
			}
			switch args[i+1] {
			case "hash", "manifest":
				opts.verify = verifyHash
			case "auto":
				opts.verify = verifyAuto
			case "full":
				opts.verify = verifyFull
			case "quick":
				opts.verify = verifyQuick
			default:
				return opts, fmt.Errorf("unknown verify mode %q (use hash, auto, full or quick)", args[i+1])
			}
			i++
		case "--video-tz":
			opts.videoTZSet = true
			if i+1 >= len(args) {
				return opts, errors.New("--video-tz needs 'utc', 'local' or a zone name like Europe/Paris")
			}
			switch strings.ToLower(args[i+1]) {
			case "":
				return opts, errors.New("--video-tz needs 'utc', 'local' or a zone name like Europe/Paris (got an empty value)")
			case "utc":
				opts.videoTZ = nil
			case "local":
				opts.videoTZ = time.Local
			default:
				loc, err := time.LoadLocation(args[i+1])
				if err != nil {
					return opts, fmt.Errorf("unknown time zone %q (use utc, local or a name like America/New_York)", args[i+1])
				}
				opts.videoTZ = loc
			}
			i++
		case "--type":
			opts.kindSet = true
			if i+1 >= len(args) {
				return opts, errors.New("--type needs 'photo', 'video', 'music' or 'all'")
			}
			switch strings.ToLower(args[i+1]) {
			case "photo", "photos":
				opts.kind = kindPhoto
			case "video", "videos":
				opts.kind = kindVideo
			case "music":
				opts.kind = kindMusic
			case "all":
				opts.kind = kindAll
			default:
				return opts, fmt.Errorf("unknown type %q (use photo, video, music or all)", args[i+1])
			}
			i++
		case "--save-plan", "--plan":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("%s needs a file name", args[i])
			}
			if args[i] == "--plan" {
				opts.planFile = args[i+1]
			} else {
				opts.savePlan = args[i+1]
			}
			i++
		case "--progress":
			opts.progress = progressOn
		case "--no-progress":
			opts.progress = progressOff
		case "--check-files":
			opts.checkFiles = true
		default:
			if strings.HasPrefix(args[i], "--") {
				return opts, fmt.Errorf("unknown flag %s", args[i])
			}
			opts.sources = append(opts.sources, args[i])
		}
	}
	if opts.kind == kindMusic && (opts.byMonth || opts.byFolder) {
		return opts, errors.New("--type music always files by artist and album; do not combine it with --layout")
	}
	return opts, nil
}

func printOrganizeUsage() {
	fmt.Fprintf(os.Stderr, "\n🗂  ORGANIZE PHOTOS BY DATE\n\n")
	fmt.Fprintf(os.Stderr, "Usage: photo-organizer organize <folder> [<folder>...] --dest <library> [--apply] [--layout day|month|folder] [--type photo|video|music|all] [--move]\n       photo-organizer organize --plan <file> [--apply] [--check-files]\n\n")
	fmt.Fprintf(os.Stderr, "Examples:\n")
	fmt.Fprintf(os.Stderr, "  photo-organizer organize /data/Photos-All --dest /tankm1/media/Library\n")
	fmt.Fprintf(os.Stderr, "  photo-organizer organize ~/Pictures /mnt/usb/DCIM --dest ~/Library --apply\n\n")
	fmt.Fprintf(os.Stderr, "Copies photos and videos into <library>/YYYY/YYYY-MM-DD/ using the EXIF\n")
	fmt.Fprintf(os.Stderr, "capture date (falling back to the date in the filename, then the file's\n")
	fmt.Fprintf(os.Stderr, "modified time). Your source folders are never changed.\n\n")
	fmt.Fprintf(os.Stderr, "  - Dry run by default: shows what would happen and writes nothing.\n")
	fmt.Fprintf(os.Stderr, "  - Files already in the library (same content) are skipped, so you can\n")
	fmt.Fprintf(os.Stderr, "    run it again after adding photos, or after an interruption.\n")
	fmt.Fprintf(os.Stderr, "  - RAW+JPG pairs and .xmp/.aae sidecars stay together in the same folder.\n")
	fmt.Fprintf(os.Stderr, "  - Same name, different content: the newcomer gets a _1, _2... suffix.\n")
	fmt.Fprintf(os.Stderr, "  - A log of every copy is written to <library>/%s/.\n", organizeLogDir)
	fmt.Fprintf(os.Stderr, "  - --layout month uses YYYY/YYYY-MM/ instead of one folder per day.\n")
	fmt.Fprintf(os.Stderr, "  - --verify hash (default) decides duplicates from size + the scan hash and reads no file content; source\n")
	fmt.Fprintf(os.Stderr, "    hashes come from fresh manifests when there are any. --verify auto|full|quick compare content (slow).\n")
	fmt.Fprintf(os.Stderr, "  - --move renames files into the library when source and library share a filesystem (instant,\n")
	fmt.Fprintf(os.Stderr, "    no extra space; the source file is gone). Files on other disks are copied and kept.\n")
	fmt.Fprintf(os.Stderr, "  - --layout folder keeps each source folder together as YYYY/YYYY-MM-DD_<folder>/, dated by its\n")
	fmt.Fprintf(os.Stderr, "    earliest clip (good for camera cards and shoots). Duplicates are still kept once.\n")
	fmt.Fprintf(os.Stderr, "  - --jobs N hashes N files at once (default 4; 1 for a single spinning disk).\n")
	fmt.Fprintf(os.Stderr, "  - --verify auto|full|quick: how duplicates are confirmed. auto compares every byte\n")
	fmt.Fprintf(os.Stderr, "    up to 64 MB and samples 16 spread points in larger files; full always reads\n")
	fmt.Fprintf(os.Stderr, "    every byte; quick samples anything over 1 MB.\n")
	fmt.Fprintf(os.Stderr, "  - --type photo|video|all: handle only photos or only videos (default all). Use it to keep\n")
	fmt.Fprintf(os.Stderr, "    them in separate libraries. A RAW+JPG pair or a Live Photo's .mov counts as a photo;\n")
	fmt.Fprintf(os.Stderr, "    photo and video runs never overlap. Other audio (.wav) is only handled by 'all'.\n")
	fmt.Fprintf(os.Stderr, "  - --type music: files songs (.mp3 .m4a .flac .ogg .wma .ape ...) as Artist/Album (Year)/NN Title.ext\n")
	fmt.Fprintf(os.Stderr, "    from their tags, else from the folder and file names (Unknown Artist). Cover art in a\n")
	fmt.Fprintf(os.Stderr, "    folder follows its album. Give it its own library, e.g. --dest <library>/music.\n")
	fmt.Fprintf(os.Stderr, "  - --video-tz utc|local|<zone>: phones record video times in UTC, so an evening clip can\n")
	fmt.Fprintf(os.Stderr, "    land on the next day. 'local' uses this computer's zone; or name one (Europe/Paris).\n")
	fmt.Fprintf(os.Stderr, "    Default utc = as written. Photos (EXIF) are never shifted.\n")
	fmt.Fprintf(os.Stderr, "  - --save-plan FILE (dry run) saves exactly what was previewed; later run\n")
	fmt.Fprintf(os.Stderr, "    'organize --plan FILE --apply' to copy precisely that. It refuses if any\n")
	fmt.Fprintf(os.Stderr, "    source file changed or any target name is now taken.\n")
}

func runOrganize(args []string) error {
	opts, err := parseOrganizeArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		printOrganizeUsage()
		return errFailed
	}
	if opts.planFile != "" {
		return runSavedPlan(opts)
	}
	if len(opts.sources) == 0 || opts.dest == "" {
		printOrganizeUsage()
		return errFailed
	}
	if opts.savePlan != "" && opts.apply {
		fmt.Fprintf(os.Stderr, "Error: --save-plan is for previews; save the plan first, then run 'organize --plan FILE --apply'\n")
		return errFailed
	}

	var sources []string
	for _, s := range opts.sources {
		abs, err := resolveExistingFolder(s)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: source folder not found: %s\n", s)
			return errFailed
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			fmt.Fprintf(os.Stderr, "Error: source is not a folder: %s\n", s)
			return errFailed
		}
		sources = append(sources, abs)
	}
	dest, err := filepath.Abs(opts.dest)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid destination path %q\n", opts.dest)
		return errFailed
	}
	// The library and the sources must be separate trees. If they overlapped,
	// the library would be read back as a source (or the source rewritten).
	realDest := resolveThroughSymlinks(dest)
	for _, s := range sources {
		realSrc := resolveThroughSymlinks(s)
		if pathWithin(realDest, realSrc) || pathWithin(realSrc, realDest) {
			fmt.Fprintf(os.Stderr, "Error: %s and the library %s overlap; choose a separate library folder\n", s, dest)
			return errFailed
		}
	}

	showProgress := progressEnabled(opts.progress)

	plan, err := buildOrganizePlan(sources, dest, opts, showProgress)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return errFailed
	}
	plan.markMoves(dest, opts.move)
	printOrganizePlan(plan, dest, opts.apply)

	if opts.savePlan != "" {
		if err := savePlanFile(opts.savePlan, sources, dest, plan); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			return errFailed
		}
		fmt.Fprintf(os.Stderr, "\nPlan saved to %s (%s files). Copy exactly that with:\n  photo-organizer organize --plan %s --apply\n",
			opts.savePlan, formatCount(len(plan.copies)), opts.savePlan)
		return nil
	}

	if opts.apply && plan.lacksSpace() {
		fmt.Fprintf(os.Stderr, "\nError: not enough free space for the library; nothing was copied.\n")
		return errFailed
	}

	if !opts.apply {
		if len(plan.copies) > 0 {
			fmt.Fprintf(os.Stderr, "\nDry run — nothing was written. Re-run with --apply to copy.\n")
		}
		return nil
	}
	if len(plan.copies) == 0 {
		// Nothing to copy, but keep what was learned about the library so the
		// next run does not read it again.
		if plan.hs.dirty {
			if _, statErr := os.Stat(dest); statErr == nil {
				if err := plan.hs.saveCache(dest, nil); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: could not save the library hash cache: %v\n", err)
				}
			}
		}
		return nil
	}

	return finishApply(plan, dest, showProgress)
}

// finishApply copies the plan, then refreshes the library manifest.
func finishApply(plan *organizePlan, dest string, showProgress bool) error {
	if n := plan.unwritableCount(); n > 0 {
		plan.printMoveAdvice()
		fmt.Fprintf(os.Stderr, "\nError: %s files cannot be moved; nothing was changed.\n", formatCount(n))
		return errFailed
	}
	failed, err := applyOrganizePlan(plan, dest, showProgress)
	if errors.Is(err, errInterrupted) {
		fmt.Fprintf(os.Stderr, "Run 'photo-organizer scan %s' to record what was copied.\n", dest)
		return errFailed
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return errFailed
	}

	if err := refreshLocalManifest(dest); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: copied files, but could not refresh the library manifest: %v\n", err)
		fmt.Fprintf(os.Stderr, "Run 'photo-organizer scan %s' to record it.\n", dest)
	}
	if failed > 0 {
		plan.printFailureSummary()
		return errFailed
	}
	return nil
}

// resolveThroughSymlinks resolves symlinks in path, including when the tail of
// the path does not exist yet (a library about to be created), so an overlap
// hidden behind a symlink is still caught.
func resolveThroughSymlinks(path string) string {
	path = filepath.Clean(path)
	rest := ""
	cur := path
	for {
		if _, err := os.Lstat(cur); err == nil {
			real, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return path
			}
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return path
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// pathWithin reports whether path is root or lies inside it.
func pathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// -----------------------------------------------------------------------------
// Planning (read-only)
// -----------------------------------------------------------------------------

func contentKey(size int64, hash string) string {
	return fmt.Sprintf("%d:%s", size, hash)
}

// isJunkDir reports folders that hold system data, thumbnails or trash rather
// than photos you took. Their contents would otherwise be copied as photos
// (Synology @eaDir alone can hold a thumbnail for every picture).
func isJunkDir(name string) bool {
	l := strings.ToLower(name)
	switch l {
	case "@eadir", "#recycle", "@recycle", ".thumbnails", "$recycle.bin",
		"system volume information", ".spotlight-v100", ".fseventsd",
		".trashes", ".trash", "__macosx", ".appledouble", ".temporaryitems",
		"lost+found", ".stversions", ".stfolder", organizeLogDir:
		return true
	}
	// Hidden folders (.rawstudio thumbnails, .cache...) hold tool litter, and a scan never
	// records them, so a plan that included them could not be checked against a manifest.
	return strings.HasPrefix(l, ".") || strings.HasSuffix(l, ".lrdata")
}

// noiseFile reports OS litter that is not worth mentioning as "left behind".
func noiseFile(name string) bool {
	switch strings.ToLower(name) {
	case "thumbs.db", "desktop.ini", ".ds_store", ".photoignore", ".localized":
		return true
	}
	return strings.HasPrefix(name, "._")
}

// libraryIndex maps content to the library files that hold it, so a source
// file can be recognised as already present.
type libraryIndex map[string][]string

type sourceFile struct {
	path  string
	size  int64
	mtime int64 // UnixNano
}

// sourceScan is what walking the source folders found.
type sourceScan struct {
	groups       map[string][]sourceFile
	skippedTypes map[string]int // unrecognised extension -> files left behind
	junkDirs     map[string]int // skipped system/thumbnail folder name -> count
}

// scanSources walks every source (read-only) and groups files that belong
// together: same folder and same name apart from the extension, so IMG_1.CR3,
// IMG_1.JPG and IMG_1.xmp are handled as one unit.
func scanSources(sources []string, showProgress bool) sourceScan {
	res := sourceScan{
		groups:       map[string][]sourceFile{},
		skippedTypes: map[string]int{},
		junkDirs:     map[string]int{},
	}
	prog := newProgressReporter("Finding files", unitFiles, 0, 0, showProgress)
	var n int64
	for _, root := range sources {
		ignore := newPhotoIgnore(root)
		filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if path != root && applePhotosInternal(path) {
					res.junkDirs["Apple Photos internals"]++ // thumbnails, derivatives, database
					return filepath.SkipDir
				}
				if path != root && isJunkDir(d.Name()) {
					res.junkDirs[d.Name()]++
					return filepath.SkipDir
				}
				return nil
			}
			if shouldSkipFile(path) || noiseFile(d.Name()) || ignore.ShouldSkip(path) {
				return nil
			}
			ext := filepath.Ext(path)
			if !isMediaFile(ext) {
				if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
					label := strings.ToLower(ext)
					if label == "" {
						label = "(no extension)"
					}
					res.skippedTypes[label]++
				}
				return nil
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			stem := strings.TrimSuffix(filepath.Base(path), ext)
			// "IMG_1.jpg.xmp" belongs with IMG_1.jpg, not in a group of its own.
			if inner := filepath.Ext(stem); isSidecarExt(ext) && isMediaFile(inner) && !isSidecarExt(inner) {
				stem = strings.TrimSuffix(stem, inner)
			}
			key := filepath.Join(filepath.Dir(path), strings.ToLower(stem))
			res.groups[key] = append(res.groups[key], sourceFile{path: path, size: info.Size(), mtime: info.ModTime().UnixNano()})
			n++
			prog.Add(1, 1)
			return nil
		})
	}
	prog.Done(fmt.Sprintf("Found %s files", formatCount(int(n))))
	attachClipSidecars(res.groups)
	return res
}

// clipSidecarName matches a camera's clip-metadata name: Sony writes C0416M01.XML beside
// C0416.MP4, so the name differs from its clip by an "M01"-style suffix.
var clipSidecarName = regexp.MustCompile(`^(.+)m\d{2}$`)

// attachClipSidecars merges a group made only of such .xml files into the group of the clip
// they describe (same folder), so the metadata travels with the video instead of being
// reported as an orphan and left behind. Groups with no matching clip are left alone.
func attachClipSidecars(groups map[string][]sourceFile) {
	for key, files := range groups {
		m := clipSidecarName.FindStringSubmatch(filepath.Base(key))
		if m == nil {
			continue
		}
		onlyXML := true
		for _, f := range files {
			if strings.ToLower(filepath.Ext(f.path)) != ".xml" {
				onlyXML = false
				break
			}
		}
		if !onlyXML {
			continue
		}
		target := filepath.Join(filepath.Dir(key), m[1])
		hasClip := false
		for _, f := range groups[target] {
			if !isSidecarExt(filepath.Ext(f.path)) {
				hasClip = true
				break
			}
		}
		if hasClip {
			groups[target] = append(groups[target], files...)
			delete(groups, key)
		}
	}
}

func isSidecarExt(ext string) bool { return sidecarExts[strings.ToLower(ext)] }

// captureFolder returns the library subfolder for a capture date.
func captureFolder(t time.Time, ok, byMonth bool) string {
	if !ok {
		return undatedFolder
	}
	if byMonth {
		return filepath.Join(t.Format("2006"), t.Format("2006-01"))
	}
	return filepath.Join(t.Format("2006"), t.Format("2006-01-02"))
}

// plausibleDate rejects the 1970 epoch, camera-clock-unset dates and the future.
func plausibleDate(t time.Time) bool {
	return t.Year() >= 1990 && t.Before(time.Now().Add(48*time.Hour))
}

// planner holds the state shared while deciding where every file goes.
type planner struct {
	dest string
	opts organizeOptions
	plan *organizePlan

	idx          libraryIndex
	taken        map[string]bool // lowercased library + planned paths
	hs           *hashStore
	plannedSrc   map[string]string    // planned library path -> source it comes from
	plannedBySrc map[string]string    // source path -> library path it will have
	dirDate      map[string]time.Time // --layout folder: earliest dated clip of each source folder
	albumOf      map[string]string    // --type music: source folder -> album folder ("" when it holds several albums)
}

func buildOrganizePlan(sources []string, dest string, opts organizeOptions, showProgress bool) (*organizePlan, error) {
	hs := newHashStore(opts.verify, opts.jobs)
	idx, taken, staleTmp, err := indexLibrary(dest, hs, showProgress, manifestHashes([]string{dest}, nil))
	if err != nil {
		return nil, fmt.Errorf("read library %s: %w", dest, err)
	}

	found := scanSources(sources, showProgress)
	otherKindFiles := 0
	covers := map[string][]sourceFile{} // --type music: album artwork by source folder
	if opts.kind != kindAll {
		for k, files := range found.groups {
			if groupKind(files) != opts.kind {
				if opts.kind == kindMusic && len(files) == 1 && isCoverArt(filepath.Base(files[0].path)) {
					covers[filepath.Dir(files[0].path)] = append(covers[filepath.Dir(files[0].path)], files[0])
				} else {
					otherKindFiles += len(files)
				}
				delete(found.groups, k)
			}
		}
	}
	keys := make([]string, 0, len(found.groups))
	var totalFiles int64
	for k, files := range found.groups {
		keys = append(keys, k)
		totalFiles += int64(len(files))
	}
	sort.Strings(keys) // deterministic: the same inputs always produce the same plan

	plan := &organizePlan{
		byFolder:       map[string]int{},
		staleTmp:       staleTmp,
		hs:             hs,
		dateSources:    map[dateSource]int{},
		jan1:           map[string]int{},
		videoZone:      opts.videoTZ,
		skippedTypes:   found.skippedTypes,
		junkDirs:       found.junkDirs,
		kind:           opts.kind,
		otherKindFiles: otherKindFiles,
	}
	pl := &planner{
		dest: dest, opts: opts, plan: plan, idx: idx, taken: taken, hs: hs,
		plannedSrc: map[string]string{}, plannedBySrc: map[string]string{},
		albumOf: map[string]string{},
	}

	prog := newProgressReporter("Examining", unitFiles, totalFiles, totalFiles, showProgress)
	// Work in batches: analyse a batch's files in parallel (hashes, dates), warm
	// the digests the duplicate checks will need, then plan sequentially so the
	// result is identical to a single-threaded run.
	const planBatch = 256
	dates := loadDateCache()
	var hashOf func(sourceFile) string
	if opts.verify == verifyHash {
		hashOf = manifestHashLookup(sources, &plan.manifestHashes)
	}
	var all []*groupInfo // --layout folder needs every date before the first file is placed
	if opts.byFolder {
		all = make([]*groupInfo, len(keys))
		parallelDo(opts.jobs, len(keys), func(i int) {
			files := found.groups[keys[i]]
			sort.Slice(files, func(a, b int) bool { return files[a].path < files[b].path })
			all[i] = analyzeGroup(files, opts.kind, opts.videoTZ, hashOf, dates)
		})
		pl.dirDate = earliestDatePerFolder(all)
	}
	for start := 0; start < len(keys); start += planBatch {
		end := start + planBatch
		if end > len(keys) {
			end = len(keys)
		}
		var infos []*groupInfo
		if all != nil {
			infos = all[start:end]
		} else {
			infos = make([]*groupInfo, end-start)
			parallelDo(opts.jobs, len(infos), func(i int) {
				files := found.groups[keys[start+i]]
				sort.Slice(files, func(a, b int) bool { return files[a].path < files[b].path })
				infos[i] = analyzeGroup(files, opts.kind, opts.videoTZ, hashOf, dates)
			})
		}
		pl.warmDigests(infos)
		for i, g := range infos {
			pl.planGroup(g)
			prog.Add(0, int64(len(found.groups[keys[start+i]])))
		}
	}
	prog.Done(fmt.Sprintf("Examined %s files", formatCount(int(totalFiles))))
	if opts.kind == kindMusic {
		pl.planCoverArt(covers)
	}
	plan.dateCacheHits = dates.hits
	if err := dates.save(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not save the date cache (next run will be slower): %v\n", err)
	}

	plan.freeBytes, plan.freeKnown = freeSpaceFor(dest)
	return plan, nil
}

// freeSpaceFor reports the free space on the filesystem that will hold dest,
// looking at the nearest folder that already exists.
func freeSpaceFor(dest string) (uint64, bool) {
	p := dest
	for {
		if _, err := os.Stat(p); err == nil {
			return diskFreeBytes(p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return 0, false
		}
		p = parent
	}
}

// groupInfo is the read-only analysis of one photo/video group. Computing it
// touches only the source files, so many groups can be analysed at once.
type groupInfo struct {
	media, sidecars []sourceFile
	empty           int
	lead            int
	hashes          []string
	date            time.Time
	source          dateSource
	dayShifted      bool       // --video-tz moved the lead video to another day
	music           *musicInfo // --type music: tags of the lead song; decides folder and name
}

func analyzeGroup(files []sourceFile, kind mediaKind, videoTZ *time.Location, hashOf func(sourceFile) string, dates *dateCache) *groupInfo {
	g := &groupInfo{}
	for _, f := range files {
		if isSidecarExt(filepath.Ext(f.path)) {
			g.sidecars = append(g.sidecars, f)
		} else if f.size == 0 {
			g.empty++ // an empty file is not a photo, and all of them look identical
		} else {
			g.media = append(g.media, f)
		}
	}
	if len(g.media) == 0 {
		return g
	}

	// The first photo (else video) sets the date for the whole group, so
	// RAW+JPG pairs and sidecars land together.
	for i, f := range g.media {
		if photoExts[strings.ToLower(filepath.Ext(f.path))] {
			g.lead = i
			break
		}
	}
	g.hashes = make([]string, len(g.media))
	for i, f := range g.media {
		if hashOf != nil {
			if h := hashOf(f); h != "" {
				g.hashes[i] = h
				continue
			}
		}
		g.hashes[i], _ = processFile(f.path)
	}
	if kind == kindMusic {
		mi := readMusicInfo(g.media[g.lead].path) // songs are filed by tags, not by date
		g.music = &mi
		return g
	}
	zone := ""
	if videoTZ != nil {
		zone = videoTZ.String()
	}
	lead := g.media[g.lead]
	if e, ok := dates.lookup(lead, zone); ok {
		g.date, g.source, g.dayShifted = e.when, e.source, e.shifted
	} else {
		g.date, g.source, g.dayShifted = captureDateShifted(lead.path, videoTZ)
		dates.store(lead, zone, g.date, g.source, g.dayShifted)
	}
	return g
}

// warmDigests precomputes, in parallel, the digests that duplicate checks in
// this batch will ask for: files whose content key already exists in the
// library or earlier in the batch.
func (pl *planner) warmDigests(infos []*groupInfo) {
	if pl.hs.mode == verifyHash {
		return // no digests are read in hash mode
	}
	seen := map[string]string{} // content key -> first path in this batch
	queued := map[string]bool{}
	var need []sourceFile
	add := func(path string, size int64) {
		if !queued[path] {
			queued[path] = true
			need = append(need, sourceFile{path: path, size: size})
		}
	}
	for _, g := range infos {
		for i, f := range g.media {
			if g.hashes[i] == "" {
				continue
			}
			k := contentKey(f.size, g.hashes[i])
			hit := false
			for _, c := range pl.idx[k] {
				if c != f.path {
					add(c, f.size)
					hit = true
				}
			}
			if first, ok := seen[k]; ok && first != f.path {
				add(first, f.size)
				hit = true
			} else if !ok {
				seen[k] = f.path
			}
			if hit {
				add(f.path, f.size)
			}
		}
	}
	pl.hs.warm(need)
}

// planGroup decides the fate of one photo/video together with its sidecars.
func (pl *planner) planGroup(g *groupInfo) {
	plan := pl.plan
	plan.emptySkipped += g.empty
	media, sidecars, hashes := g.media, g.sidecars, g.hashes
	if len(media) == 0 {
		plan.orphanSidecars += len(sidecars)
		return
	}
	lead := g.lead
	date, source := g.date, g.source
	hasDate := plausibleDate(date)
	folder := captureFolder(date, hasDate, pl.opts.byMonth)
	if pl.opts.byFolder {
		folder = pl.unitFolder(filepath.Dir(media[lead].path))
	}
	if g.music != nil {
		folder = musicFolder(*g.music)
		hasDate = false
		srcDir := filepath.Dir(media[lead].path)
		if prev, seen := pl.albumOf[srcDir]; seen && prev != folder {
			pl.albumOf[srcDir] = "" // several albums in one folder: artwork cannot be assigned
		} else if !seen {
			pl.albumOf[srcDir] = folder
		}
	}

	// placed records where each source file's content lives (or will live) in
	// the library, so sidecars can be put beside it.
	placed := map[string]string{}
	byName := map[string]string{} // lowercased base name -> source path

	for i, f := range media {
		byName[strings.ToLower(filepath.Base(f.path))] = f.path
		if hashes[i] == "" {
			plan.unreadable = append(plan.unreadable, f.path)
			continue
		}
		k := contentKey(f.size, hashes[i])

		if dupOf := pl.firstIdentical(pl.idx[k], f.path, f.size); dupOf != "" {
			if pl.hs.mode == verifyHash {
				plan.hashOnlyDups++
			} else if !pl.hs.wantsFull(f.size) {
				plan.sampledDups++
			}
			plan.duplicates++
			plan.duplicateBytes += f.size
			if pathWithin(dupOf, pl.dest) {
				placed[f.path] = dupOf
			} else {
				placed[f.path] = pl.plannedBySrc[dupOf]
			}
			continue
		}

		name := filepath.Base(f.path)
		if g.music != nil {
			name = musicFileName(*g.music, name)
		}
		dst := uniqueDestination(filepath.Join(pl.dest, folder), name, pl.taken)
		pl.reserve(dst, f.path)
		pl.idx[k] = append(pl.idx[k], f.path) // later copies of this content in the run are duplicates
		placed[f.path] = dst

		plan.addCopy(plannedCopy{src: f.path, dst: dst, size: f.size, hash: hashes[i], mtime: f.mtime, date: date, hasDate: hasDate},
			strings.SplitN(folder, string(filepath.Separator), 2)[0])
		if g.music != nil {
			if !g.music.tagged {
				plan.untaggedMusic++
			}
			continue
		}
		if !hasDate {
			plan.undated++
		}
		plan.noteDate(date, source, hasDate, media[lead].path)
		if g.dayShifted {
			plan.videoShifted++
		}
	}

	// Sidecars are never judged by content alone: two photos can legitimately
	// have identical .xmp files. Each goes beside its own photo, named after it.
	for _, sc := range sidecars {
		ext := filepath.Ext(sc.path)
		stem := strings.TrimSuffix(filepath.Base(sc.path), ext)

		var base string
		dotted := false
		if owner, ok := byName[strings.ToLower(stem)]; ok { // IMG_1.jpg.xmp style
			base, dotted = placed[owner], true
		} else {
			base = placed[media[lead].path]
		}
		if base == "" {
			plan.orphanSidecars++
			continue
		}
		var target string
		if dotted {
			target = base + ext
		} else {
			// A clip's own metadata keeps its suffix: C0416M01.XML stays beside C0416.MP4.
			extra := ""
			mediaStem := strings.TrimSuffix(filepath.Base(media[lead].path), filepath.Ext(media[lead].path))
			if len(stem) > len(mediaStem) && strings.EqualFold(stem[:len(mediaStem)], mediaStem) {
				extra = stem[len(mediaStem):]
			}
			target = strings.TrimSuffix(base, filepath.Ext(base)) + extra + ext
		}

		if pl.taken[strings.ToLower(target)] {
			existing := target
			if from, ok := pl.plannedSrc[target]; ok {
				existing = from
			}
			if sameContent(existing, sc.path) {
				plan.duplicates++
				plan.duplicateBytes += sc.size
			} else {
				plan.conflictSidecars = append(plan.conflictSidecars, sc.path)
			}
			continue
		}
		pl.reserve(target, sc.path)
		plan.addCopy(plannedCopy{src: sc.path, dst: target, size: sc.size, mtime: sc.mtime, date: date, hasDate: hasDate}, "")
	}
}

// noteDate records how a copied file was dated, for the summary.
func (p *organizePlan) noteDate(date time.Time, source dateSource, hasDate bool, leadPath string) {
	p.dateSources[source]++
	if source == dateFromModTime && len(p.mtimeExamples) < 3 {
		p.mtimeExamples = append(p.mtimeExamples, leadPath)
	}
	if hasDate && (source == dateFromEXIF || source == dateFromVideo) && date.Month() == time.January && date.Day() == 1 {
		p.jan1[date.Format("2006-01-02")]++
	}
}

func (pl *planner) reserve(dst, src string) {
	pl.taken[strings.ToLower(dst)] = true
	pl.plannedSrc[dst] = src
	pl.plannedBySrc[src] = dst
}

func (p *organizePlan) addCopy(c plannedCopy, yearFolder string) {
	p.copies = append(p.copies, c)
	p.copyBytes += c.size
	if yearFolder != "" {
		p.byFolder[yearFolder]++
	}
}

// firstIdentical returns the first candidate with the same content as path.
// The scan hash only samples the first and last 32KB, so a match there is
// confirmed against a stronger digest (see dupcheck.go) before a file is
// called a duplicate — a near-identical but different photo is never dropped.
func (pl *planner) firstIdentical(candidates []string, path string, size int64) string {
	for _, c := range candidates {
		if pl.hs.same(c, path, size) {
			return c
		}
	}
	return ""
}

// sameContent compares two small files byte for byte (used for sidecars).
func sameContent(a, b string) bool {
	fa, err := os.Open(a)
	if err != nil {
		return false
	}
	defer fa.Close()
	fb, err := os.Open(b)
	if err != nil {
		return false
	}
	defer fb.Close()
	ia, err1 := fa.Stat()
	ib, err2 := fb.Stat()
	if err1 != nil || err2 != nil || ia.Size() != ib.Size() {
		return false
	}
	bufA := make([]byte, 256<<10)
	bufB := make([]byte, 256<<10)
	for {
		na, ea := io.ReadFull(fa, bufA)
		nb, eb := io.ReadFull(fb, bufB)
		if na != nb || !bytes.Equal(bufA[:na], bufB[:nb]) {
			return false
		}
		aDone := ea == io.EOF || ea == io.ErrUnexpectedEOF
		bDone := eb == io.EOF || eb == io.ErrUnexpectedEOF
		if aDone || bDone {
			return aDone && bDone
		}
		if ea != nil || eb != nil {
			return false
		}
	}
}

// uniqueDestination picks dir/name, or dir/name_1.ext, _2... when that path is
// already in the library or already planned. Comparison ignores case so the
// result is also safe on case-insensitive filesystems.
func uniqueDestination(dir, name string, taken map[string]bool) string {
	candidate := filepath.Join(dir, name)
	if !taken[strings.ToLower(candidate)] {
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate
		}
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for n := 1; ; n++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, n, ext))
		if taken[strings.ToLower(candidate)] {
			continue
		}
		if _, err := os.Lstat(candidate); errors.Is(err, fs.ErrNotExist) {
			return candidate
		}
	}
}

// topCounts renders "a ×3, b ×1" for the largest entries.
func topCounts(m map[string]int, limit int) string {
	type kv struct {
		k string
		n int
	}
	var all []kv
	for k, n := range m {
		all = append(all, kv{k, n})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].n != all[j].n {
			return all[i].n > all[j].n
		}
		return all[i].k < all[j].k
	})
	var parts []string
	for i, e := range all {
		if i == limit {
			parts = append(parts, fmt.Sprintf("and %d more", len(all)-limit))
			break
		}
		parts = append(parts, fmt.Sprintf("%s ×%s", e.k, formatCount(e.n)))
	}
	return strings.Join(parts, ", ")
}

func (p *organizePlan) lacksSpace() bool {
	return p.freeKnown && uint64(p.copyBytes-p.moveBytes) > p.freeBytes
}

// printDateSummary shows where the dates came from and flags the doubtful ones.
func (p *organizePlan) printDateSummary() {
	var parts []string
	for _, src := range []dateSource{dateFromEXIF, dateFromVideo, dateFromFilename, dateFromModTime} {
		if n := p.dateSources[src]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s", src, formatCount(n)))
		}
	}
	if len(parts) > 0 {
		fmt.Fprintf(os.Stderr, "Dates taken from: %s\n", strings.Join(parts, " · "))
	}
	if p.videoZone != nil {
		fmt.Fprintf(os.Stderr, "Video times shown in %s: %s filed under a different day than their UTC date\n",
			zoneLabel(p.videoZone), formatCount(p.videoShifted))
	}
	if n := p.dateSources[dateFromModTime]; n > 0 {
		fmt.Fprintf(os.Stderr, "⚠  %s files have no date inside them and are placed by file modified time, which a copy or restore\n"+
			"   changes — check these, e.g. %s\n", formatCount(n), strings.Join(p.mtimeExamples, ", "))
	}
	var suspect []string
	for day, n := range p.jan1 {
		if n >= 10 {
			suspect = append(suspect, fmt.Sprintf("%s (%s files)", day, formatCount(n)))
		}
	}
	sort.Strings(suspect)
	if len(suspect) > 0 {
		fmt.Fprintf(os.Stderr, "⚠  Many files are dated January 1st — a camera with an unset clock does this: %s\n",
			strings.Join(suspect, ", "))
	}
}

func printOrganizePlan(p *organizePlan, dest string, apply bool) {
	verb := "Would copy"
	if apply {
		verb = "Will copy"
	}
	if p.move {
		verb = strings.Replace(verb, "copy", "move", 1)
	}
	fmt.Fprintf(os.Stderr, "\n%s %s files (%s) into %s\n", verb, formatCount(len(p.copies)), formatSize(p.copyBytes), dest)
	if p.move {
		fmt.Fprintf(os.Stderr, "   --move: %s of that is on the library's filesystem and is renamed (the source file is gone afterwards, no space used);\n"+
			"   the rest is copied and its source is kept.\n", formatSize(p.moveBytes))
	}
	p.printMoveAdvice()
	fmt.Fprintf(os.Stderr, "Skipping %s files (%s) already in the library or duplicated within the sources\n",
		formatCount(p.duplicates), formatSize(p.duplicateBytes))
	if p.hashOnlyDups > 0 {
		fmt.Fprintf(os.Stderr, "   %s of those were matched by size and scan hash (first and last 32 KB) without reading the files;\n"+
			"   use --verify auto or --verify full to compare the content\n", formatCount(p.hashOnlyDups))
	}
	if p.dateCacheHits > 0 {
		fmt.Fprintf(os.Stderr, "Dates of %s source files were remembered from an earlier run (not re-read)\n", formatCount(p.dateCacheHits))
	}
	if p.manifestHashes > 0 {
		fmt.Fprintf(os.Stderr, "Hashes of %s source files came from fresh manifests (not re-read)\n", formatCount(p.manifestHashes))
	}
	if p.sampledDups > 0 {
		fmt.Fprintf(os.Stderr, "   %s of those are large files confirmed by sampling 16 points across the file;\n"+
			"   use --verify full to compare every byte\n", formatCount(p.sampledDups))
	}
	if p.emptySkipped > 0 {
		fmt.Fprintf(os.Stderr, "Skipping %s empty (0-byte) files\n", formatCount(p.emptySkipped))
	}
	if p.kind == kindMusic {
		fmt.Fprintf(os.Stderr, "Only music in this run (--type music): %s other files (photos, videos, documents) were not looked at;\n"+
			"   album artwork follows its songs (%s copied, %s left because the folder holds several albums).\n",
			formatCount(p.otherKindFiles), formatCount(p.coverArt), formatCount(p.coverSkipped))
		if p.untaggedMusic > 0 {
			fmt.Fprintf(os.Stderr, "⚠  %s songs have no tags and are filed by their folder and file names (artist: %s)\n",
				formatCount(p.untaggedMusic), unknownArtist)
		}
	} else if p.kind != kindAll {
		other := "video"
		if p.kind == kindVideo {
			other = "photo"
		}
		fmt.Fprintf(os.Stderr, "Only %s files in this run (--type %s). %s files belong to the %s side and were not looked at;\n"+
			"   run again with --type %s into its own library to handle them. Keep them in the source until then.\n",
			p.kind, p.kind, formatCount(p.otherKindFiles), other, other)
	}
	if p.orphanSidecars > 0 {
		fmt.Fprintf(os.Stderr, "Ignoring %s sidecar files with no photo or video to attach to\n", formatCount(p.orphanSidecars))
	}
	if p.undated > 0 {
		fmt.Fprintf(os.Stderr, "%s files have no usable date and go to %s/\n", formatCount(p.undated), undatedFolder)
	}
	if len(p.staleTmp) > 0 {
		fmt.Fprintf(os.Stderr, "Found %d leftover temp file(s) from an interrupted run; --apply removes the ones older than %s\n",
			len(p.staleTmp), staleTmpAge)
	}
	if p.kind != kindMusic {
		p.printDateSummary()
	}
	if len(p.junkDirs) > 0 {
		fmt.Fprintf(os.Stderr, "Skipped system/thumbnail folders: %s\n", topCounts(p.junkDirs, 6))
	}
	if len(p.unreadable) > 0 {
		fmt.Fprintf(os.Stderr, "⚠  %d unreadable file(s) skipped, e.g. %s\n", len(p.unreadable), p.unreadable[0])
	}
	if len(p.conflictSidecars) > 0 {
		fmt.Fprintf(os.Stderr, "⚠  %d sidecar(s) differ from the one already beside their photo and were not copied, e.g. %s\n",
			len(p.conflictSidecars), p.conflictSidecars[0])
	}
	if len(p.skippedTypes) > 0 {
		total := 0
		for _, n := range p.skippedTypes {
			total += n
		}
		fmt.Fprintf(os.Stderr, "⚠  %s other files are NOT photos/videos and will not be copied: %s\n",
			formatCount(total), topCounts(p.skippedTypes, 8))
		fmt.Fprintf(os.Stderr, "   They stay only in the source — keep them before you retire or delete it.\n")
	}
	if p.freeKnown {
		if p.lacksSpace() {
			fmt.Fprintf(os.Stderr, "⚠  Not enough free space: need %s, only %s available\n",
				formatSize(p.copyBytes-p.moveBytes), formatSize(int64(p.freeBytes)))
		} else {
			fmt.Fprintf(os.Stderr, "Free space at the library: %s\n", formatSize(int64(p.freeBytes)))
		}
	}

	if len(p.byFolder) > 0 {
		folders := make([]string, 0, len(p.byFolder))
		for f := range p.byFolder {
			folders = append(folders, f)
		}
		sort.Strings(folders)
		if p.kind == kindMusic {
			sort.SliceStable(folders, func(i, j int) bool { return p.byFolder[folders[i]] > p.byFolder[folders[j]] })
			fmt.Fprintf(os.Stderr, "\n%s artists; the largest:\n", formatCount(len(folders)))
			for i, f := range folders {
				if i == 12 {
					break
				}
				fmt.Fprintf(os.Stderr, "  %-40s %s files\n", f, formatCount(p.byFolder[f]))
			}
		} else {
			fmt.Fprintf(os.Stderr, "\nBy year:\n")
			for _, f := range folders {
				fmt.Fprintf(os.Stderr, "  %-8s %s files\n", f, formatCount(p.byFolder[f]))
			}
		}
	}
	if !apply && len(p.copies) > 0 {
		fmt.Fprintf(os.Stderr, "\nExamples:\n")
		step := len(p.copies)/5 + 1
		for i := 0; i < len(p.copies); i += step {
			rel, _ := filepath.Rel(dest, p.copies[i].dst)
			fmt.Fprintf(os.Stderr, "  %s\n    -> %s\n", p.copies[i].src, rel)
		}
	}
}

// -----------------------------------------------------------------------------
// Applying (the only part that writes — and only inside the library)
// -----------------------------------------------------------------------------

// staleTmpAge is how old a leftover temp file must be before it is removed.
// A copy in progress keeps updating its file, so anything this old is dead.
const staleTmpAge = time.Hour

// errInterrupted means the user stopped the run with Ctrl-C or SIGTERM.
var errInterrupted = errors.New("interrupted")

// removeStaleTemp deletes temp files an earlier, killed run left behind.
func removeStaleTemp(paths []string) int {
	removed := 0
	for _, p := range paths {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < staleTmpAge {
			continue
		}
		if os.Remove(p) == nil {
			removed++
		}
	}
	return removed
}

// ctxWriter stops a copy in the middle of a file once ctx is cancelled.
type ctxWriter struct {
	ctx context.Context
	w   io.Writer
}

func (c ctxWriter) Write(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.w.Write(b)
}

func applyOrganizePlan(p *organizePlan, dest string, showProgress bool) (failed int, err error) {
	// Ctrl-C (or SIGTERM) finishes cleanly: the half-written file is removed and
	// the log is written. A second Ctrl-C kills the process immediately.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() { <-ctx.Done(); stop() }()

	if n := removeStaleTemp(p.staleTmp); n > 0 {
		fmt.Fprintf(os.Stderr, "Removed %d leftover temp file(s) from an earlier interrupted run\n", n)
	}

	logDir := filepath.Join(dest, organizeLogDir)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return 0, fmt.Errorf("create log folder: %w", err)
	}
	logPath := filepath.Join(logDir, "organize-"+time.Now().Format("20060102-150405")+".csv")
	lf, err := os.Create(logPath)
	if err != nil {
		return 0, fmt.Errorf("create log: %w", err)
	}
	defer lf.Close()
	lw := csv.NewWriter(lf)
	defer lw.Flush()
	lw.Write([]string{"source", "library_path", "size_bytes", "status"})

	prog := newProgressReporter("Copying", unitBytes, p.copyBytes, int64(len(p.copies)), showProgress)
	copied := 0
	var added []newCopy
	for _, c := range p.copies {
		if ctx.Err() != nil {
			break
		}
		prog.Note(filepath.Base(c.src))
		var err error
		verbDone := "copied"
		if p.move && !inApplePhotos(c.src) && sameFilesystem(c.src, filepath.Dir(c.dst)) {
			err = moveIntoLibrary(c)
			verbDone = "moved"
		} else {
			err = safeCopyIntoLibrary(ctx, c, prog)
		}
		if err != nil {
			prog.Clear()
			if ctx.Err() != nil {
				break
			}
			fmt.Fprintf(os.Stderr, "  failed: %s: %v\n", c.src, err)
			lw.Write([]string{c.src, c.dst, fmt.Sprint(c.size), "failed: " + err.Error()})
			if p.failCauses == nil {
				p.failCauses = map[string]int{}
			}
			p.failCauses[failureCause(err)]++
			failed++
			continue
		}
		lw.Write([]string{c.src, c.dst, fmt.Sprint(c.size), verbDone})
		if c.hash != "" { // photos and videos, not sidecars
			added = append(added, newCopy{dst: c.dst, size: c.size, mtime: c.mtime, partial: c.hash, from: c.src})
		}
		copied++
		prog.Add(0, 1)
	}
	// Remember what is now in the library so the next run does not re-read it.
	if p.hs != nil {
		if err := p.hs.saveCache(dest, added); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not save the library hash cache (next run will be slower): %v\n", err)
		}
	}
	if ctx.Err() != nil {
		prog.Clear()
		fmt.Fprintf(os.Stderr, "\nInterrupted after copying %s of %s files. The file being copied was discarded;\n"+
			"everything already copied is complete. Run the same command again to continue.\n",
			formatCount(copied), formatCount(len(p.copies)))
		fmt.Fprintf(os.Stderr, "Log: %s\n", logPath)
		return failed, errInterrupted
	}
	prog.Done(fmt.Sprintf("Copied %s files (%s)", formatCount(copied), formatSize(p.copyBytes)))
	fmt.Fprintf(os.Stderr, "Log: %s\n", logPath)
	return failed, nil
}

// safeCopyIntoLibrary copies c.src to c.dst without ever replacing an existing
// file: the bytes go to a temporary name first, are size-checked, and are then
// linked into place (which fails if the name is taken). The source is only read.
func safeCopyIntoLibrary(ctx context.Context, c plannedCopy, prog *progressReporter) (err error) {
	dir := filepath.Dir(c.dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	src, err := os.Open(c.src)
	if err != nil {
		return err
	}
	defer src.Close()
	srcInfo, err := src.Stat()
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, organizeTmpPrefix+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			os.Remove(tmpName)
		}
	}()

	n, copyErr := io.Copy(ctxWriter{ctx, &progressWriter{tmp, prog}}, src)
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		return copyErr
	}
	if n != c.size || n != srcInfo.Size() {
		return fmt.Errorf("size changed while copying (%d bytes read, expected %d)", n, c.size)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return err
	}
	// Keep the original modified time so date-based tools still see the truth.
	os.Chtimes(tmpName, srcInfo.ModTime(), srcInfo.ModTime())

	if err := os.Link(tmpName, c.dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s appeared during the run; not overwriting", c.dst)
		}
		// Filesystem without hard links: rename after confirming the name is free.
		if _, statErr := os.Lstat(c.dst); statErr == nil {
			return fmt.Errorf("%s appeared during the run; not overwriting", c.dst)
		}
		return os.Rename(tmpName, c.dst)
	}
	return os.Remove(tmpName)
}

// zoneLabel names a --video-tz zone for the summary. "Local" alone says nothing
// on a server, so it also shows the zone this computer is actually using.
func zoneLabel(loc *time.Location) string {
	if loc == time.Local {
		abbr, off := time.Now().Zone()
		return fmt.Sprintf("this computer's zone (%s, UTC%+d)", abbr, off/3600)
	}
	return loc.String()
}

// earliestDatePerFolder finds, for each source folder, the earliest plausible capture date
// among its groups, so every file of a folder lands in one library folder.
func earliestDatePerFolder(infos []*groupInfo) map[string]time.Time {
	out := map[string]time.Time{}
	for _, g := range infos {
		if g == nil || len(g.media) == 0 || !plausibleDate(g.date) {
			continue
		}
		dir := filepath.Dir(g.media[g.lead].path)
		if cur, ok := out[dir]; !ok || g.date.Before(cur) {
			out[dir] = g.date
		}
	}
	return out
}

// unitFolder names the library folder for a source folder: YYYY/YYYY-MM-DD_<label>, dated by
// the folder's earliest clip. Folders without a usable date go to undated/<label>.
func (pl *planner) unitFolder(dir string) string {
	label := folderLabel(dir)
	d, ok := pl.dirDate[dir]
	if !ok {
		return filepath.Join(undatedFolder, label)
	}
	return filepath.Join(d.Format("2006"), d.Format("2006-01-02")+"_"+label)
}

// dateOnlyPart matches a path part that is just a year (2025), a month (2025-07) or a day
// (2025-07-25). The library folder already starts with the date, so repeating it in the
// label only adds noise.
var dateOnlyPart = regexp.MustCompile(`^(19|20)\d\d(-\d\d){0,2}$`)

// folderLabel builds a short readable name from the last two parts of a folder path,
// ignoring the generic card folder DCIM and parts that are only a year or date:
// ".../dji-action4/DCIM/DJI_001" -> "dji-action4_DJI_001";
// ".../Photos/Originals/2025/2025-07-25" -> "Photos_Originals". A folder named only by a date keeps it.
func folderLabel(dir string) string {
	var parts, dated []string
	for _, p := range strings.Split(filepath.ToSlash(dir), "/") {
		switch {
		case p == "" || strings.EqualFold(p, "DCIM"):
		case dateOnlyPart.MatchString(p):
			dated = append(dated, p)
		default:
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 && len(dated) > 0 {
		parts = dated[len(dated)-1:]
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	label := strings.Join(parts, "_")
	label = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		return r
	}, label)
	label = strings.TrimSpace(label)
	if label == "" {
		return "folder"
	}
	return label
}

// sameFilesystem reports whether file a and the nearest existing folder at or above b live
// on the same device, so a rename between them is possible and uses no space.
func sameFilesystem(a, b string) bool {
	da, ok := deviceOf(a)
	if !ok {
		return false
	}
	for p := b; ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil {
			db, ok := deviceOf(p)
			return ok && da == db
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// markMoves records which planned copies --move will rename instead of copy.
func (p *organizePlan) markMoves(dest string, move bool) {
	p.move = move
	p.moveBytes = 0
	p.movableBytes = 0
	p.unwritable = nil
	writable := map[string]bool{}
	for _, c := range p.copies {
		if inApplePhotos(c.src) || !sameFilesystem(c.src, filepath.Dir(c.dst)) {
			continue // files inside an Apple Photos library are copied, never renamed out
		}
		p.movableBytes += c.size
		if !move {
			continue
		}
		p.moveBytes += c.size
		// A rename removes the file from its source folder, which needs write permission there.
		dir := filepath.Dir(c.src)
		ok, seen := writable[dir]
		if !seen {
			ok = canModifyDir(dir)
			writable[dir] = ok
		}
		if !ok {
			if p.unwritable == nil {
				p.unwritable = map[string]int{}
			}
			p.unwritable[dir]++
		}
	}
}

// unwritableCount is the number of files --move cannot rename out of their source folder.
func (p *organizePlan) unwritableCount() int {
	n := 0
	for _, c := range p.unwritable {
		n += c
	}
	return n
}

// printMoveAdvice explains what --move will do and flags the two ways it goes wrong:
// source folders we may not rename out of, and (without --move) files that could have been
// renamed instead of copied.
func (p *organizePlan) printMoveAdvice() {
	if n := p.unwritableCount(); n > 0 {
		dirs := make([]string, 0, len(p.unwritable))
		for d := range p.unwritable {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		fmt.Fprintf(os.Stderr, "⚠  --move cannot rename %s files: you have no write permission on their source folder (a rename removes the file from it):\n", formatCount(n))
		for i, d := range dirs {
			if i == 5 {
				fmt.Fprintf(os.Stderr, "     ... and %d more folders\n", len(dirs)-5)
				break
			}
			fmt.Fprintf(os.Stderr, "     %s (%s files)\n", d, formatCount(p.unwritable[d]))
		}
		fmt.Fprintf(os.Stderr, "   Fix the ownership (e.g. sudo chown -R $USER <source>) before --apply; apply will refuse until then.\n")
	}
	if !p.move && p.movableBytes > 0 {
		fmt.Fprintf(os.Stderr, "ℹ  %s of this is on the library's filesystem and would be renamed instantly, with no extra space, using --move\n"+
			"   (the source files are then gone). Without it, everything is copied and the sources are kept.\n", formatSize(p.movableBytes))
	}
}

// failureCause sorts a failed copy/move into a short cause, so the summary can say what to do.
func failureCause(err error) string {
	switch {
	case errors.Is(err, fs.ErrPermission) || strings.Contains(err.Error(), "permission denied"):
		return "permission"
	case strings.Contains(err.Error(), "appeared during the run"):
		return "exists"
	case strings.Contains(err.Error(), "changed since the plan") || strings.Contains(err.Error(), "size changed"):
		return "changed"
	}
	return "other"
}

// printFailureSummary groups the failures by cause, each with the right next step. Retrying only
// helps for "other"; the rest need a fix or a fresh plan first.
func (p *organizePlan) printFailureSummary() {
	advice := []struct{ key, text string }{
		{"permission", "permission denied: you cannot write to the source folder (--move) or the library. Fix the ownership, then re-run; retrying alone will not help"},
		{"exists", "target name already taken: the file is already in the library or was put there by an earlier run. Make a fresh plan (--save-plan) so it is skipped; retrying will not help"},
		{"changed", "file changed since the plan was made: make a fresh plan (--save-plan)"},
		{"other", "other errors: re-run the same command to retry them"},
	}
	fmt.Fprintf(os.Stderr, "\n")
	for _, a := range advice {
		if n := p.failCauses[a.key]; n > 0 {
			fmt.Fprintf(os.Stderr, "⚠  %s file(s) failed — %s\n", formatCount(n), a.text)
		}
	}
}

// moveIntoLibrary renames c.src to c.dst without ever replacing an existing file. It checks
// that the source still has the size and modified time the plan saw, links it into place (which
// fails if the name is taken) and only then removes the old name.
func moveIntoLibrary(c plannedCopy) error {
	st, err := os.Lstat(c.src)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() != c.size || st.ModTime().UnixNano() != c.mtime {
		return fmt.Errorf("%s changed since the plan; not moving it", c.src)
	}
	if err := os.MkdirAll(filepath.Dir(c.dst), 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(c.dst); err == nil {
		return fmt.Errorf("%s appeared during the run; not overwriting", c.dst)
	}
	if err := os.Link(c.src, c.dst); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("%s appeared during the run; not overwriting", c.dst)
		}
		return os.Rename(c.src, c.dst) // no hard links here; the name was checked free above
	}
	return os.Remove(c.src)
}

// manifestHashes returns a lookup of scan hashes from the fresh manifest rows of the given roots: a
// row counts only while the file still has its recorded size and modified time. It returns nil when
// no manifest exists. hits, when given, counts the lookups that succeeded.
func manifestHashes(roots []string, hits *int) func(path string, size, mtime int64) string {
	rows := map[string]ManifestRow{}
	for _, root := range roots {
		abs, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		src, ok := manifestCovering(abs)
		if !ok {
			continue
		}
		prefix := abs + string(filepath.Separator)
		for _, r := range src.Rows {
			if p := rowPath(src, r); r.PartialHash != "" && (p == abs || strings.HasPrefix(p, prefix)) {
				rows[p] = r
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}
	var mu sync.Mutex
	return func(path string, size, mtime int64) string {
		r, ok := rows[path]
		if !ok || r.SizeBytes != size || r.FileModified != time.Unix(0, mtime).Format(manifestTimeLayout) {
			return ""
		}
		if hits != nil {
			mu.Lock()
			*hits++
			mu.Unlock()
		}
		return r.PartialHash
	}
}

// manifestHashLookup adapts manifestHashes to source files.
func manifestHashLookup(sources []string, hits *int) func(sourceFile) string {
	f := manifestHashes(sources, hits)
	if f == nil {
		return nil
	}
	return func(sf sourceFile) string { return f(sf.path, sf.size, sf.mtime) }
}

// planCoverArt copies each folder's cover images into the album folder its songs were filed in.
// A folder whose songs went to several albums is skipped: the artwork would be in the wrong one.
func (pl *planner) planCoverArt(covers map[string][]sourceFile) {
	dirs := make([]string, 0, len(covers))
	for d := range covers {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		album := pl.albumOf[d]
		files := covers[d]
		if album == "" {
			pl.plan.coverSkipped += len(files)
			continue
		}
		sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
		for _, f := range files {
			if f.size == 0 {
				continue
			}
			hash, _ := processFile(f.path)
			if hash == "" {
				pl.plan.unreadable = append(pl.plan.unreadable, f.path)
				continue
			}
			target := filepath.Join(pl.dest, album, filepath.Base(f.path))
			if pl.taken[strings.ToLower(target)] {
				existing := target
				if from, ok := pl.plannedSrc[target]; ok {
					existing = from
				}
				if sameContent(existing, f.path) {
					pl.plan.duplicates++
					pl.plan.duplicateBytes += f.size
					continue
				}
			}
			dst := uniqueDestination(filepath.Join(pl.dest, album), filepath.Base(f.path), pl.taken)
			pl.reserve(dst, f.path)
			pl.plan.addCopy(plannedCopy{src: f.path, dst: dst, size: f.size, hash: hash, mtime: f.mtime}, "")
			pl.plan.coverArt++
		}
	}
}
