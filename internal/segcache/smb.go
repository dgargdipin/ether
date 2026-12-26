package segcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudsoda/go-smb2"
)

type NAS struct{ Share, Username, Password string }

var (
	errNASAddress = errors.New("Enter a NAS address like smb://nas/share/folder.")
	errNASLogin   = errors.New("The NAS rejected that username or password.")
	errNASShare   = errors.New("That share doesn't exist.")
	errNASOpen    = errors.New("Ether can't open this folder on the NAS.")
)

type smbAddress struct {
	host, share, folder string
	port                int
}

func parseSMB(value string) (smbAddress, error) {
	value = strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if strings.HasPrefix(value, "//") {
		value = "smb:" + value
	}
	u, err := url.Parse(value)
	if err != nil || !strings.EqualFold(u.Scheme, "smb") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return smbAddress{}, errNASAddress
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\:\x00") {
			return smbAddress{}, errNASAddress
		}
	}
	var port int
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return smbAddress{}, errNASAddress
		}
	}
	return smbAddress{u.Hostname(), parts[0], strings.Join(parts[1:], "\\"), port}, nil
}

type smbFiles struct {
	address        smbAddress
	user           string
	password       string
	domain         string
	requireSigning bool

	mu      sync.Mutex
	conn    net.Conn
	session *smb2.Session
	share   *smb2.Share
	retryAt time.Time
	backoff time.Duration
	lastErr error
	dialing bool
	closed  bool
}

func newSMBFiles(nas NAS) (*smbFiles, error) {
	address, err := parseSMB(nas.Share)
	if err != nil {
		return nil, err
	}
	user := nas.Username
	var domain string
	if d, u, ok := strings.Cut(user, "\\"); ok {
		domain, user = d, u
	}
	requireSigning := user != "" || nas.Password != ""
	if user == "" && nas.Password == "" {
		user = "Guest"
	}
	return &smbFiles{
		address:        address,
		user:           user,
		password:       nas.Password,
		domain:         domain,
		requireSigning: requireSigning,
	}, nil
}

func (s *smbFiles) unreachable() error {
	return fmt.Errorf("Can't reach the NAS at %s.", s.address.host)
}

func smbStatus(err error) uint32 {
	var status *smb2.ResponseError
	if errors.As(err, &status) {
		return status.Code
	}
	return 0
}

func (s *smbFiles) connect(ctx context.Context) (net.Conn, *smb2.Session, *smb2.Share, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	port := s.address.port
	if port == 0 {
		port = 445
	}
	address := net.JoinHostPort(s.address.host, strconv.Itoa(port))
	tcpConn, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, nil, s.unreachable()
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = tcpConn.SetDeadline(deadline)
	}
	dialer := smb2.Dialer{
		Negotiator: smb2.Negotiator{RequireMessageSigning: s.requireSigning},
		Initiator: &smb2.NTLMInitiator{
			User:     s.user,
			Password: s.password,
			Domain:   s.domain,
		},
	}
	session, err := dialer.DialConn(ctx, tcpConn, address)
	if err != nil {
		_ = tcpConn.Close()
		if errors.Is(err, os.ErrPermission) {
			return nil, nil, nil, errNASLogin
		}
		switch smbStatus(err) {
		case 0xc0000022, 0xc0000064, 0xc000006a, 0xc000006d, 0xc000006e, 0xc000006f, 0xc0000070, 0xc0000071, 0xc0000072, 0xc0000234:
			return nil, nil, nil, errNASLogin
		}
		var network net.Error
		var transport *smb2.TransportError
		if ctx.Err() != nil || errors.As(err, &network) || errors.As(err, &transport) {
			return nil, nil, nil, s.unreachable()
		}
		return nil, nil, nil, errors.New("Ether couldn't sign in to the NAS. Check its file sharing settings.")
	}
	unc := fmt.Sprintf(`\\%s\%s`, s.address.host, s.address.share)
	share, err := session.WithContext(ctx).Mount(unc)
	if err == nil {
		_ = tcpConn.SetDeadline(time.Time{})
		return tcpConn, session, share, nil
	}
	_ = tcpConn.Close()
	if smbStatus(err) == 0xc00000cc || errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, errNASShare
	}
	var network net.Error
	var transport *smb2.TransportError
	if ctx.Err() != nil || errors.As(err, &network) || errors.As(err, &transport) {
		return nil, nil, nil, s.unreachable()
	}
	return nil, nil, nil, errNASOpen
}

func (s *smbFiles) connection(ctx context.Context) (*smb2.Share, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, fs.ErrClosed
	}
	if s.share != nil {
		share := s.share
		s.mu.Unlock()
		return share, nil
	}
	if s.dialing || time.Now().Before(s.retryAt) {
		err := s.lastErr
		s.mu.Unlock()
		if err == nil {
			err = s.unreachable()
		}
		return nil, err
	}
	s.dialing = true
	s.mu.Unlock()

	conn, session, share, err := s.connect(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialing = false
	if s.closed {
		if conn != nil {
			_ = conn.Close()
		}
		return nil, fs.ErrClosed
	}
	if err != nil {
		s.backoff = min(max(time.Second, 2*s.backoff), time.Minute)
		s.retryAt, s.lastErr = time.Now().Add(s.backoff), err
		return nil, err
	}
	s.conn, s.session, s.share, s.backoff, s.lastErr = conn, session, share, 0, nil
	return share, nil
}

func (s *smbFiles) result(share *smb2.Share, err error) error {
	if err == nil {
		return nil
	}
	var transport *smb2.TransportError
	status := smbStatus(err)
	if !errors.Is(err, context.DeadlineExceeded) && !errors.As(err, &transport) &&
		status != 0xc00000c9 && status != 0xc0000203 && status != 0xc000035c {
		return err
	}
	s.mu.Lock()
	if s.share == share {
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.conn, s.session, s.share = nil, nil, nil
		s.retryAt = time.Now().Add(time.Second)
	}
	s.mu.Unlock()
	return s.unreachable()
}

func (s *smbFiles) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn, s.session, s.share = nil, nil, nil
	}
}

func (s *smbFiles) path(name string) string {
	if name == "." {
		return s.address.folder
	}
	name = strings.ReplaceAll(filepath.ToSlash(name), "/", "\\")
	if s.address.folder == "" {
		return name
	}
	return s.address.folder + "\\" + name
}

func smbOp[T any](ctx context.Context, s *smbFiles, op func(*smb2.Share) (T, error)) (T, error) {
	share, err := s.connection(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	value, err := op(share)
	return value, s.result(share, err)
}

type smbFile struct {
	*smb2.File
	share *smb2.Share
	store *smbFiles
}

func (f smbFile) Read(b []byte) (int, error) {
	n, err := f.File.Read(b)
	return n, f.store.result(f.share, err)
}
func (f smbFile) Write(b []byte) (int, error) {
	n, err := f.File.Write(b)
	return n, f.store.result(f.share, err)
}
func (f smbFile) Stat() (fs.FileInfo, error) {
	info, err := f.File.Stat()
	return info, f.store.result(f.share, err)
}
func (f smbFile) Sync() error  { return f.store.result(f.share, f.File.Sync()) }
func (f smbFile) Close() error { return f.store.result(f.share, f.File.Close()) }

func (s *smbFiles) OpenFile(ctx context.Context, name string, flags int, mode fs.FileMode) (cacheFile, error) {
	return smbOp(ctx, s, func(share *smb2.Share) (cacheFile, error) {
		f, err := share.WithContext(ctx).OpenFile(s.path(name), flags, mode)
		if err != nil {
			return nil, err
		}
		return smbFile{f, share, s}, nil
	})
}
func (s *smbFiles) ReadFile(ctx context.Context, name string) ([]byte, error) {
	return smbOp(ctx, s, func(share *smb2.Share) ([]byte, error) {
		return share.WithContext(ctx).ReadFile(s.path(name))
	})
}
func (s *smbFiles) Stat(ctx context.Context, name string) (fs.FileInfo, error) {
	return smbOp(ctx, s, func(share *smb2.Share) (fs.FileInfo, error) {
		return share.WithContext(ctx).Stat(s.path(name))
	})
}
func (s *smbFiles) Lstat(ctx context.Context, name string) (fs.FileInfo, error) {
	return smbOp(ctx, s, func(share *smb2.Share) (fs.FileInfo, error) {
		return share.WithContext(ctx).Lstat(s.path(name))
	})
}
func (s *smbFiles) ReadDir(ctx context.Context, name string) ([]fs.DirEntry, error) {
	return smbOp(ctx, s, func(share *smb2.Share) ([]fs.DirEntry, error) {
		list, err := share.WithContext(ctx).ReadDir(s.path(name))
		if err != nil {
			return nil, err
		}
		entries := make([]fs.DirEntry, 0, len(list))
		for _, info := range list {
			entries = append(entries, fs.FileInfoToDirEntry(info))
		}
		return entries, nil
	})
}
func (s *smbFiles) MkdirAll(ctx context.Context, name string, mode fs.FileMode) error {
	_, err := smbOp(ctx, s, func(share *smb2.Share) (struct{}, error) {
		return struct{}{}, share.WithContext(ctx).MkdirAll(s.path(name), mode)
	})
	return err
}
func (s *smbFiles) Remove(ctx context.Context, name string) error {
	_, err := smbOp(ctx, s, func(share *smb2.Share) (struct{}, error) {
		return struct{}{}, share.WithContext(ctx).Remove(s.path(name))
	})
	return err
}

func (s *smbFiles) diskUsage() (int64, int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	info, err := smbOp(ctx, s, func(share *smb2.Share) (smb2.FileFsInfo, error) {
		return share.WithContext(ctx).Statfs(s.path("."))
	})
	if err != nil {
		return 0, 0, err
	}
	unit := info.BlockSize() * info.FragmentSize()
	return int64(info.TotalBlockCount() * unit), int64(info.AvailableBlockCount() * unit), nil
}

// RecoverNAS initializes an offline pool after startup, then publishes it
// atomically to cache callers. An active pool reconnects on its next operation.
func (c *Cache) RecoverNAS(ctx context.Context) error {
	if c.shared == nil || c.shared.smb == nil {
		return nil
	}
	for delay := time.Second; !c.shared.ready.Load(); delay = min(delay*2, time.Minute) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.shared.initialize(attempt)
		cancel()
		if err == nil {
			return nil
		}
	}
	return nil
}
