package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Every uploaded or fetched source file is kept byte-for-byte so parsers can be
// improved later and data re-derived (e.g. altitude, which earlier importers
// dropped and which could not be recovered because originals were discarded).
var originalsDir = flag.String("originals-dir", "/var/lib/safecast/originals",
	"directory where original uploaded/fetched files are kept (empty = disabled)")

var unsafeNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// originalPath returns <dir>/<first two track chars>/<trackID>/<safe filename>.
func originalPath(dir, trackID, filename string) string {
	name := unsafeNameChars.ReplaceAllString(filepath.Base(filename), "_")
	name = strings.Trim(name, ".")
	if name == "" {
		name = "upload"
	}
	safeTrack := unsafeNameChars.ReplaceAllString(trackID, "_")
	shard := safeTrack
	if len(shard) > 2 {
		shard = shard[:2]
	}
	return filepath.Join(dir, shard, safeTrack, name)
}

// saveOriginal stores content atomically and never overwrites an existing file
// (a numeric suffix is added instead). Failures are logged, not fatal: losing the
// archive copy must not block the import itself.
func saveOriginal(trackID, filename string, content []byte) {
	go saveOriginalS3(trackID, filename, append([]byte(nil), content...))
	dir := strings.TrimSpace(*originalsDir)
	if dir == "" || len(content) == 0 {
		return
	}
	if err := writeOriginal(dir, trackID, filename, content); err != nil {
		log.Printf("[originals] track %s file %s: %v", trackID, filename, err)
	}
}

func writeOriginal(dir, trackID, filename string, content []byte) error {
	target := originalPath(dir, trackID, filename)
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}
	for i := 1; ; i++ {
		if _, err := os.Stat(target); os.IsNotExist(err) {
			break
		}
		base := originalPath(dir, trackID, filename)
		ext := filepath.Ext(base)
		target = fmt.Sprintf("%s_%d%s", strings.TrimSuffix(base, ext), i, ext)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".part-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(content)
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		os.Remove(tmp.Name())
		if werr != nil {
			return werr
		}
		return cerr
	}
	if err := os.Chmod(tmp.Name(), 0o640); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), target)
}
