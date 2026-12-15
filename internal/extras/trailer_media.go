package extras

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"strconv"
)

const trailerSizeSuffix = ".size"

var errInvalidTrailerMP4 = errors.New("trailer is not a bounded MP4 file")

// Inspect MP4 box boundaries without reading the sample payload.
func validateTrailerMP4(f io.ReaderAt, size int64) error {
	var header [8]byte
	var movie, samples bool
	for offset := int64(0); offset < size; {
		if _, err := f.ReadAt(header[:], offset); err != nil {
			return errInvalidTrailerMP4
		}
		length := uint64(binary.BigEndian.Uint32(header[:4]))
		kind := string(header[4:])
		headerSize := uint64(len(header))
		switch length {
		case 0:
			length = uint64(size - offset)
		case 1:
			if _, err := f.ReadAt(header[:], offset+8); err != nil {
				return errInvalidTrailerMP4
			}
			length = binary.BigEndian.Uint64(header[:])
			headerSize = 16
		}
		if length < headerSize || length > uint64(size-offset) {
			return errInvalidTrailerMP4
		}
		if offset == 0 && (kind != "ftyp" || length < headerSize+8) {
			return errInvalidTrailerMP4
		}
		movie = movie || (kind == "moov" && length >= headerSize+8)
		samples = samples || (kind == "mdat" && length > headerSize)
		offset += int64(length)
	}
	if !movie || !samples {
		return errInvalidTrailerMP4
	}
	return nil
}

func validateStagedMP4(path string, maxBytes int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > maxBytes {
		return errInvalidTrailerMP4
	}
	return validateTrailerMP4(f, info.Size())
}

// Record the exact length before making a validated generation visible.
func (s *Service) publishTrailer(stage, path string, size int64) error {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return publishTrailerLocked(stage, path, size)
}

func publishTrailerLocked(stage, path string, size int64) error {
	if err := os.WriteFile(path+trailerSizeSuffix, []byte(strconv.FormatInt(size, 10)), 0600); err != nil {
		return err
	}
	if err := os.Rename(stage, path); err != nil {
		_ = os.Remove(path + trailerSizeSuffix)
		return err
	}
	return nil
}

func (s *Service) publishStagedTrailer(stage, path string) error {
	info, err := os.Stat(stage)
	if err != nil {
		return err
	}
	return s.publishTrailer(stage, path, info.Size())
}

// Upgrade a pre-existing cache file on first use after validating its structure.
func (s *Service) openTrailerFile(path string, cap int64) (*os.File, error) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	return s.openTrailerFileLocked(path, cap)
}

func (s *Service) openTrailerFileLocked(path string, cap int64) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		_ = s.evictTrailerLocked(path)
		return nil, errInvalidTrailerMP4
	}
	if info.Size() > cap {
		return nil, ErrCacheTooLarge
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, err := readTrailerSize(path + trailerSizeSuffix)
	if os.IsNotExist(err) {
		if err := validateTrailerMP4(f, info.Size()); err == nil {
			_ = os.WriteFile(path+trailerSizeSuffix, []byte(strconv.FormatInt(info.Size(), 10)), 0600)
			return f, nil
		}
	}
	if err != nil && !os.IsNotExist(err) {
		_ = f.Close()
		return nil, err
	}
	if size, parseErr := strconv.ParseInt(string(data), 10, 64); err == nil && parseErr == nil && size == info.Size() {
		return f, nil
	}
	_ = f.Close()
	_ = s.evictTrailerLocked(path)
	return nil, errInvalidTrailerMP4
}

func readTrailerSize(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 21))
}
