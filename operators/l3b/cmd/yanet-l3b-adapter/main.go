package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"os"

	l3boperator "github.com/yanet-platform/yanet2/operators/l3b"
)

func main() {
	source := flag.String("source", "", "input YAML file")
	path := flag.String("output", "", "operator services.yaml path")
	previous := flag.Uint64("previous", 0, "expected published version (zero on first publication)")
	version := flag.Uint64("version", 0, "new snapshot version")
	checksum := flag.String("sha256", "", "expected source SHA-256 in hexadecimal")
	flag.Parse()
	digest, err := hex.DecodeString(*checksum)
	if flag.NArg() != 0 || *source == "" || *path == "" || *version <= *previous || err != nil || len(digest) != 32 {
		flag.Usage()
		os.Exit(2)
	}
	if err := l3boperator.PublishServicesSnapshot(*path, *source, *previous, *version, [32]byte(digest)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
