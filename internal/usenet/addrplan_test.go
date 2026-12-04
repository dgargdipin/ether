package usenet

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func TestAddrPlanRaceAndFamilyBlacklist(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	v6a := netip.MustParseAddr("2001:db8::1")
	v6b := netip.MustParseAddr("2001:db8::2")
	v4a := netip.MustParseAddr("192.0.2.10")
	v4b := netip.MustParseAddr("192.0.2.11")

	ap := newAddrPlan("news.example.com", 563, true)
	ap.now = func() time.Time { return now }
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6a, v6b, v4a, v4b}, nil
	}

	// Scenario 1: All candidates fail, with IPv6 failing and IPv4 also failing;
	// verify racing caps at <=6 and returns an error.
	// Scenario 2: IPv6 family fails completely while IPv4 is not yet tried or
	// when IPv6 fails in a mixed race where all fail -> test family blacklisting:
	// First, test racing where v6a/v6b fail immediately and v4b wins faster than v4a.
	ap.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		ip := netip.MustParseAddr(host)
		if ip.Is6() {
			return nil, errors.New("network unreachable")
		}
		if ip == v4a {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}

	conn, err := ap.dialContext(context.Background(), "tcp", "news.example.com:563")
	if err != nil {
		t.Fatalf("dialContext failed: %v", err)
	}
	_ = conn.Close()
	if got := ap.preferredIP(); got != v4b {
		t.Fatalf("preferredIP = %v, want %v", got, v4b)
	}

	// Now simulate all candidates failing on a fresh plan where v6 fails and v4 fails,
	// and verify that when only v6 fails in single-family or mixed failure, blacklisting works.
	ap2 := newAddrPlan("news2.example.com", 563, true)
	ap2.now = func() time.Time { return now }
	ap2.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6a, v4a}, nil
	}
	// Make only v6a fail when dialed alone via noteFamilyFailure.
	ap2.noteFamilyFailure([]netip.Addr{v6a}) // pre-populate addrs first
	_, _ = ap2.candidates(context.Background(), "tcp")
	ap2.noteFamilyFailure([]netip.Addr{v6a})

	cands, err := ap2.candidates(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) != 1 || cands[0] != v4a {
		t.Fatalf("candidates after v6 blacklist = %v, want [%v]", cands, v4a)
	}

	// If v4 also gets blacklisted, both blacklists reset so we never brick the pool.
	ap2.noteFamilyFailure([]netip.Addr{v4a})
	cands, err = ap2.candidates(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("candidates after both families blacklisted: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("candidates after both blacklisted = %v, want 2 addresses", cands)
	}
}

func TestAddrPlanBodyRateRepinning(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	ipSlow := netip.MustParseAddr("192.0.2.1")
	ipFast := netip.MustParseAddr("192.0.2.2")

	ap := newAddrPlan("news.example.com", 563, true)
	ap.now = func() time.Time { return now }
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{ipSlow, ipFast}, nil
	}
	_, _ = ap.candidates(context.Background(), "tcp")

	// Seed 4 warm transfers on ipSlow at 1 MiB/s.
	for i := 0; i < addrRepinMinSamples; i++ {
		if ap.noteBodyRate(ipSlow, 256<<10, 256*time.Millisecond) {
			t.Fatalf("unexpected repin on initial preferred ipSlow sample %d", i)
		}
	}
	if got := ap.preferredIP(); got != ipSlow {
		t.Fatalf("preferredIP = %v, want %v", got, ipSlow)
	}

	// Transfers smaller than 64 KiB are ignored.
	if ap.noteBodyRate(ipFast, 16<<10, time.Millisecond) {
		t.Fatalf("unexpected repin on small transfer")
	}

	// 3 fast transfers on ipFast at 2 MiB/s (< 4 samples): no repin yet.
	for i := 0; i < addrRepinMinSamples-1; i++ {
		if ap.noteBodyRate(ipFast, 512<<10, 256*time.Millisecond) {
			t.Fatalf("repin triggered before min samples at i=%d", i)
		}
	}
	// 4th fast transfer (>=25% faster than ipSlow): repins to ipFast!
	if !ap.noteBodyRate(ipFast, 512<<10, 256*time.Millisecond) {
		t.Fatalf("expected repin to ipFast on 4th sample")
	}
	if got := ap.preferredIP(); got != ipFast {
		t.Fatalf("preferredIP = %v, want %v", got, ipFast)
	}

	// Candidates should now rank ipFast first.
	cands, err := ap.candidates(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) < 2 || cands[0] != ipFast {
		t.Fatalf("candidates order = %v, want %v first", cands, ipFast)
	}

	// Within the 30s anti-thrash cooldown, even if ipSlow suddenly bursts 4x faster, it cannot repin.
	for i := 0; i < addrRepinMinSamples*2; i++ {
		if ap.noteBodyRate(ipSlow, 2<<20, 100*time.Millisecond) {
			t.Fatalf("repin occurred inside 30s anti-thrash cooldown")
		}
	}
	if got := ap.preferredIP(); got != ipFast {
		t.Fatalf("preferredIP = %v, want %v during cooldown", got, ipFast)
	}

	// Advance past cooldown: now a sustained faster rate on ipSlow can repin.
	now = now.Add(addrRepinCooldown + time.Second)
	if !ap.noteBodyRate(ipSlow, 2<<20, 100*time.Millisecond) {
		t.Fatalf("expected repin after cooldown elapsed")
	}
	if got := ap.preferredIP(); got != ipSlow {
		t.Fatalf("preferredIP = %v, want %v after cooldown", got, ipSlow)
	}
}

func TestAddrPlanBalancesIPv4AndIPv6Candidates(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	// Seven IPv4 records and one IPv6 record: without family balancing the
	// first six candidates are all IPv4 and IPv6 is starved, so the mix
	// assertion below fails if the balancing is removed.
	v6 := netip.MustParseAddr("2607:bc40:102::1")
	var v4s []netip.Addr
	for i := 20; i < 27; i++ {
		v4s = append(v4s, netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i)))
	}

	ap := newAddrPlan("aunews.example.com", 563, true)
	ap.now = func() time.Time { return now }
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return append(append([]netip.Addr{}, v4s...), v6), nil
	}

	cands, err := ap.candidates(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) != addrMaxRaceCandidates {
		t.Fatalf("len(cands) = %d, want %d", len(cands), addrMaxRaceCandidates)
	}
	var gotV4, gotV6 int
	for _, ip := range cands {
		if ip.Is4() {
			gotV4++
		} else {
			gotV6++
		}
	}
	if gotV4 != 5 || gotV6 != 1 {
		t.Fatalf("family mix = %d v4 / %d v6, want 5 v4 / 1 v6 (%v)", gotV4, gotV6, cands)
	}

	// Simulate IPv6 hanging (blackholed in IPv4-only pod) while IPv4 connects immediately.
	ap.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		ip := netip.MustParseAddr(host)
		if ip.Is6() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := ap.dialContext(ctx, "tcp", "aunews.example.com:563")
	if err != nil {
		t.Fatalf("dialContext failed when IPv6 blackholed: %v", err)
	}
	_ = conn.Close()
	if !ap.preferredIP().Is4() {
		t.Fatalf("preferredIP = %v, want IPv4", ap.preferredIP())
	}
}

func TestAddrPlanDialContextTCP4Filter(t *testing.T) {
	v6 := netip.MustParseAddr("2607:bc40:102::3")
	v4 := netip.MustParseAddr("192.0.2.30")

	ap := newAddrPlan("aunews.example.com", 563, true)
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6, v4}, nil
	}
	var dialed []string
	ap.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = append(dialed, network+":"+addr)
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	conn, err := ap.dialContext(context.Background(), "tcp4", "aunews.example.com:563")
	if err != nil {
		t.Fatalf("dialContext(tcp4) failed: %v", err)
	}
	_ = conn.Close()
	if len(dialed) != 1 || dialed[0] != "tcp4:192.0.2.30:563" {
		t.Fatalf("dialed = %v, want [tcp4:192.0.2.30:563]", dialed)
	}
}

func TestAddrPlanPrefersIPv4HeadStart(t *testing.T) {
	v6 := netip.MustParseAddr("2607:bc40:102::1")
	v4 := netip.MustParseAddr("192.0.2.40")

	// Case 1: DNS returns IPv6 first, then IPv4. IPv4 sorts first and connects
	// before v4HeadStart expires, so IPv6 is never dialed.
	ap := newAddrPlan("aunews.example.com", 563, true)
	ap.v4HeadStart = 200 * time.Millisecond
	ap.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6, v4}, nil
	}
	cands, err := ap.candidates(context.Background(), "tcp")
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) != 2 || cands[0] != v4 || cands[1] != v6 {
		t.Fatalf("candidates = %v, want [%v %v]", cands, v4, v6)
	}
	var v6Dialed atomic.Int32
	ap.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		if netip.MustParseAddr(host).Is6() {
			v6Dialed.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	conn, err := ap.dialContext(context.Background(), "tcp", "aunews.example.com:563")
	if err != nil {
		t.Fatalf("dialContext failed: %v", err)
	}
	_ = conn.Close()
	if v6Dialed.Load() != 0 {
		t.Fatalf("IPv6 was dialed %d times despite fast IPv4 connect", v6Dialed.Load())
	}

	// Case 2: IPv4 fails immediately -> IPv6 starts immediately without waiting
	// for v4HeadStart.
	ap2 := newAddrPlan("aunews2.example.com", 563, true)
	ap2.v4HeadStart = 5 * time.Second
	ap2.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6, v4}, nil
	}
	ap2.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		if netip.MustParseAddr(host).Is4() {
			return nil, errors.New("network unreachable")
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn2, err := ap2.dialContext(ctx, "tcp", "aunews2.example.com:563")
	if err != nil {
		t.Fatalf("dialContext fallback to IPv6 failed: %v", err)
	}
	_ = conn2.Close()
	if got := ap2.preferredIP(); got != v6 {
		t.Fatalf("preferredIP = %v, want %v", got, v6)
	}

	// Case 3: IPv4 hangs past v4HeadStart -> IPv6 starts after head-start and wins.
	ap3 := newAddrPlan("aunews3.example.com", 563, true)
	ap3.v4HeadStart = 20 * time.Millisecond
	ap3.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{v6, v4}, nil
	}
	ap3.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		if netip.MustParseAddr(host).Is4() {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	ctx3, cancel3 := context.WithTimeout(context.Background(), time.Second)
	defer cancel3()
	conn3, err := ap3.dialContext(ctx3, "tcp", "aunews3.example.com:563")
	if err != nil {
		t.Fatalf("dialContext head-start fallback to IPv6 failed: %v", err)
	}
	_ = conn3.Close()
	if got := ap3.preferredIP(); got != v6 {
		t.Fatalf("preferredIP = %v, want %v", got, v6)
	}
}
