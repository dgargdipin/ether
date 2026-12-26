package backup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// A tar header needs the entry size before its contents. Store the dump as
// consecutive, individually sized parts followed by its total size and digest.
// The part size bounds buffering and the disk checks, regardless of dump size.
const (
	logicalPart     = LogicalDumpFile + ".part"
	logicalEnd      = LogicalDumpFile + ".end"
	logicalPartSize = 1 << 20
)

type logicalSummary struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func writeLogicalBundle(ctx context.Context, export func(context.Context, io.Writer) error, tw *tar.Writer, created time.Time) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, w := io.Pipe()
	exported := make(chan error, 1)
	go func() {
		err := export(ctx, w)
		w.CloseWithError(err)
		exported <- err
	}()

	// Validate the dump as it is written. The archive is only published when
	// validation succeeds, so no readback or staged dump is needed.
	validating, validateInput := io.Pipe()
	validation := make(chan error, 1)
	go func() {
		_, err := store.ValidateLogical(validating)
		if err == nil {
			_, err = io.Copy(io.Discard, validating)
		}
		validating.CloseWithError(err)
		validation <- err
	}()

	hash := sha256.New()
	var size int64
	buf := make([]byte, logicalPartSize)
	writeParts := func() error {
		input := io.TeeReader(r, validateInput)
		for {
			n, err := io.ReadFull(input, buf)
			size += int64(n)
			switch err {
			case nil, io.EOF, io.ErrUnexpectedEOF:
			default:
				return err
			}
			if n > 0 {
				if err := writeLogicalEntry(tw, logicalPart, buf[:n], created); err != nil {
					return err
				}
				hash.Write(buf[:n])
			}
			if err != nil {
				return nil
			}
		}
	}
	err := writeParts()
	if err != nil {
		cancel()
	}
	r.CloseWithError(err)
	validateInput.CloseWithError(err)
	if exportErr := <-exported; err == nil {
		err = exportErr
	}
	if validationErr := <-validation; err == nil {
		err = validationErr
	}
	if err != nil {
		return fmt.Errorf("could not back up the database after reading %d bytes: %w", size, err)
	}

	raw, err := json.Marshal(logicalSummary{Size: size, SHA256: hex.EncodeToString(hash.Sum(nil))})
	if err != nil {
		return err
	}
	return writeLogicalEntry(tw, logicalEnd, raw, created)
}

func writeLogicalEntry(tw *tar.Writer, name string, data []byte, created time.Time) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(data)), ModTime: created}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func extractLogicalBundle(ctx context.Context, tr *tar.Reader, h *tar.Header, path string, space *stageSpace) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}()

	hash := sha256.New()
	dst := io.MultiWriter(space.writer(f), hash)
	var size int64
	for h.Name == logicalPart {
		if err := ctx.Err(); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > logicalPartSize || h.Size > math.MaxInt64-size {
			return errors.New("invalid database part in backup")
		}
		// Read exactly what the tar header declares. The disk writer checks
		// free space as bytes arrive across all parts.
		if n, err := io.CopyN(dst, tr, h.Size); err != nil {
			return fmt.Errorf("could not restore the database after writing %d bytes: %w", size+n, err)
		}
		size += h.Size
		h, err = tr.Next()
		if err != nil {
			return fmt.Errorf("could not read the end of the database backup: %w", err)
		}
	}
	if h.Name != logicalEnd || h.Typeflag != tar.TypeReg || h.Size <= 0 || h.Size > maxBundleMetadata {
		return errors.New("missing or invalid end of database backup")
	}
	var summary logicalSummary
	dec := json.NewDecoder(tr)
	if err := dec.Decode(&summary); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("invalid end of database backup")
	}
	if summary.Size != size || summary.SHA256 != hex.EncodeToString(hash.Sum(nil)) {
		return errors.New("database backup size or checksum does not match")
	}
	return nil
}
