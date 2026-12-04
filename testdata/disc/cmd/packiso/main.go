// Command packiso packages a disc directory tree (VIDEO_TS/ or BDMV/) into a
// deterministic ISO 9660 image using internal/iso/isotest.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/iso/isotest"
)

func main() {
	label := flag.String("label", "ETHER_DISC", "ISO 9660 volume label")
	dir := flag.String("dir", "", "source directory containing VIDEO_TS or BDMV")
	out := flag.String("out", "", "output .iso path")
	flag.Parse()

	if *dir == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "usage: packiso -label LABEL -dir DIR -out OUT.iso")
		os.Exit(2)
	}

	absOut, err := filepath.Abs(*out)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var files []isotest.File
	err = filepath.WalkDir(*dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		absP, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		if absP == absOut {
			return nil
		}
		rel, err := filepath.Rel(*dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(strings.ToUpper(rel), "VIDEO_TS/") && !strings.HasPrefix(strings.ToUpper(rel), "BDMV/") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files = append(files, isotest.File{Path: rel, Data: data})
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "packiso: no VIDEO_TS/ or BDMV/ files found")
		os.Exit(1)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	img := isotest.Build(*label, files)
	if err := os.WriteFile(*out, img, 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
