// Command igdump renders HDMV IG sprite atlases, scene JSON and preview
// PNGs from a menu clip (M2TS) of an already-decrypted Blu-ray backup.
//
// Usage: igdump [-pid 0] <clip.m2ts> <outdir> [sound.bdmv]
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/braedonsaunders/ether/internal/disc/hdmv/ig"
)

func main() {
	pid := flag.Int("pid", 0, "IG PID (0 = first 0x14xx)")
	flag.Parse()
	if flag.NArg() < 2 {
		fmt.Fprintln(os.Stderr, "usage: igdump [-pid N] <clip.m2ts> <outdir> [sound.bdmv]")
		os.Exit(2)
	}
	f, err := os.Open(flag.Arg(0))
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	var st *ig.Stream
	if *pid != 0 {
		st, err = ig.DemuxPID(f, uint16(*pid))
	} else {
		st, err = ig.Demux(f)
	}
	if err != nil {
		fatal(err)
	}
	var sounds *ig.SoundData
	if flag.NArg() > 2 {
		data, err := os.ReadFile(flag.Arg(2))
		if err != nil {
			fatal(err)
		}
		sounds, err = ig.ParseSoundBDMV(data)
		if err != nil {
			fatal(err)
		}
	}
	for _, ds := range st.DisplaySets {
		if err := ig.DumpDisplaySet(flag.Arg(1), ds, sounds); err != nil {
			fatal(err)
		}
	}
	fmt.Printf("pid 0x%04x, %d display set(s) -> %s\n", st.PID, len(st.DisplaySets), flag.Arg(1))
}
func fatal(err error) { fmt.Fprintln(os.Stderr, err); os.Exit(1) }
