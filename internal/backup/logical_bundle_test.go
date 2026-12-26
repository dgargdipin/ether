package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRestoreLogicalBundleFormats(t *testing.T) {
	ctx := context.Background()
	created := time.Now().UTC()
	conf := []byte(`{"server":{}}`)
	dump := `{"format":"ether-logical","version":1,"dialect":"postgres","migrations":{}}
{"table":"example","columns":["body"],"types":["text"]}
["` + strings.Repeat("a", 2*logicalPartSize) + `"]
{"end":true,"tables":1,"rows":1}
`
	digest := func(data []byte) string {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:])
	}
	for _, name := range []string{"v0.4.1 layout", "streamed", "corrupted part"} {
		t.Run(name, func(t *testing.T) {
			var archive bytes.Buffer
			tw := tar.NewWriter(&archive)
			m := Manifest{
				Version: 1, Dialect: "postgres", Created: created,
				LogicalParts: name != "v0.4.1 layout",
				SHA256:       map[string]string{"config.json": digest(conf)},
			}
			if !m.LogicalParts {
				m.SHA256[LogicalDumpFile] = digest([]byte(dump))
			}
			if err := writeManifest(tw, &tar.Header{Name: "manifest.json", Mode: 0600}, m); err != nil {
				t.Fatal(err)
			}
			if err := writeLogicalEntry(tw, "config.json", conf, created); err != nil {
				t.Fatal(err)
			}
			var err error
			if m.LogicalParts {
				err = writeLogicalBundle(ctx, func(_ context.Context, w io.Writer) error {
					_, err := io.WriteString(w, dump)
					return err
				}, tw, created)
			} else {
				err = writeLogicalEntry(tw, LogicalDumpFile, []byte(dump), created)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if name == "corrupted part" {
				at := bytes.Index(archive.Bytes(), []byte(strings.Repeat("a", 64)))
				if at == -1 {
					t.Fatal("missing database part")
				}
				archive.Bytes()[at] = 'b'
			}
			var bundle bytes.Buffer
			gz := gzip.NewWriter(&bundle)
			if _, err := archive.WriteTo(gz); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(t.TempDir(), "restored")
			err = RestoreBundle(ctx, &bundle, dest)
			if name == "corrupted part" {
				if err == nil || !strings.Contains(err.Error(), "checksum") {
					t.Fatalf("expected database checksum failure, got %v", err)
				}
				if _, err := os.Stat(dest); !os.IsNotExist(err) {
					t.Fatalf("restore destination exists after checksum failure: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dest, LogicalDumpFile))
			if err != nil || string(got) != dump {
				t.Fatalf("restored logical dump differs: %d bytes, %v", len(got), err)
			}
		})
	}
}
