package dvd

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

type Domain uint8

const (
	FirstPlay Domain = iota + 1
	VMGM
	VTSM
	TitleDomain
)

type MenuID int

const (
	TitleMenu MenuID = iota + 2
	RootMenu
	SubpictureMenu
	AudioMenu
	AngleMenu
	ChapterMenu
)

var ErrLoop = errors.New("dvd: navigation did not reach playback within its execution budget")

type Options struct {
	Language string
	Now      func() time.Time
	Random   *rand.Rand
	// Zero uses a permissive mask derived from the disc's advertised regions.
	RegionMask uint16
}

type location struct {
	domain                  Domain
	vts, pgc, program, cell int
}

type resumePoint struct {
	location
	regs       [5]uint16
	offset     time.Duration
	order      []int
	orderIndex int
}

// Presentation describes the current DVD cell. Sector addresses are inclusive
// and relative to its domain's VOB set. Offset is relative to the cell.
type Presentation struct {
	Domain                                       Domain
	VTS, PGC, Program, Cell                      int
	Title, Chapter, Chapters                     int
	Video                                        VideoAttributes
	Palette                                      [16]uint32
	Sectors                                      CellAddress
	VOBUs                                        []uint32 // entire domain's ascending VOBU map, immutable
	Duration, Offset, PGCPosition, TitlePosition time.Duration
	Still                                        byte // seconds, or 255 for infinite
	WaitingStill                                 bool
	Button                                       int
	Buttons                                      []Button
	Audio, Subpicture, Angle                     uint16
	Serial                                       uint64 // increments each time a cell starts
	RootMenu                                     bool
	Ended                                        bool
}

// VM owns the mutable player state for one serialized disc session.
type VM struct {
	disc *Disc
	opts Options
	now  func() time.Time
	rng  *rand.Rand
	sprm [24]uint16
	gprm [16]gprm
	location
	current         *PGC
	offset          time.Duration
	started, ended  bool
	waitingStill    bool
	deadline, timer time.Time
	resume          *resumePoint
	order           []int
	orderIndex      int
	serial          uint64
	buttonsLocked   bool
	navUserOps      uint32
	numSelectable   int
	buttons         []Button
}

func NewVM(d *Disc, opts Options) *VM {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	random := opts.Random
	if random == nil {
		random = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}
	return &VM{disc: d, opts: opts, now: now, rng: random}
}

func (v *VM) Start(topMenu bool) error {
	return v.start(topMenu, nil)
}

func (v *VM) start(topMenu bool, probe menuProbe) error {
	if v.disc == nil {
		return fmt.Errorf("dvd: no disc loaded")
	}
	v.reset()
	if topMenu {
		menu, err := v.findTopMenu(probe)
		if err != nil {
			return err
		}
		if menu != nil {
			*v = *menu
			return nil
		}
	}
	return v.startFirstPlay()
}

func (v *VM) reset() {
	*v = VM{disc: v.disc, opts: v.opts, now: v.now, rng: v.rng, started: true}
	language := strings.ToLower(v.opts.Language)
	if len(language) != 2 {
		language = "en"
	}
	lang := be.Uint16([]byte(language))
	v.sprm = [24]uint16{0: lang, 1: 15, 2: 62, 3: 1, 4: 1, 5: 1, 7: 1, 8: 1 << 10, 12: 'U'<<8 | 'S', 13: 15, 14: 0xc00, 15: 0x7cfc, 16: lang, 18: lang, 20: v.opts.RegionMask}
	if v.sprm[20] == 0 {
		allowed := ^v.disc.RegionProhibited
		v.sprm[20] = uint16(allowed & -allowed)
		if v.sprm[20] == 0 {
			v.sprm[20] = 1
		}
	}
}

func (v *VM) startFirstPlay() error {
	if v.disc.FirstPlay == nil && len(v.chains(VMGM, 0)) == 0 {
		for _, title := range v.disc.Titles {
			if v.menuPGC(VTSM, title.VTS, RootMenu) != 0 {
				return v.run(rootMenu(title))
			}
		}
		return v.run(transition{op: jumpTitle, a: 1})
	}
	return v.run(transition{op: jumpSystem})
}

func (v *VM) SPRM(n int) uint16 {
	if n < 0 || n >= len(v.sprm) {
		return 0
	}
	return v.register(byte(0x80 + n))
}

func (v *VM) GPRM(n int) uint16 {
	if n < 0 || n >= len(v.gprm) {
		return 0
	}
	return v.register(byte(n))
}

func (v *VM) Stop() {
	v.ended = true
	v.deadline, v.timer = time.Time{}, time.Time{}
	v.buttons = nil
}

func index[T any](list []T, n int) (value T) {
	if n > 0 && n <= len(list) {
		return list[n-1]
	}
	return value
}

func (v *VM) chains(domain Domain, vts int) []*PGC {
	if domain == TitleDomain {
		if set := v.disc.TitleSets[vts]; set != nil {
			return set.Chains
		}
		return nil
	}
	info := v.domainInfo(domain, vts)
	if info == nil || len(info.Languages) == 0 {
		return nil
	}
	for _, lang := range info.Languages {
		if lang.Language == v.sprm[0] {
			return lang.Chains
		}
	}
	return info.Languages[0].Chains
}

func (v *VM) domainInfo(domain Domain, vts int) *DomainInfo {
	switch domain {
	case FirstPlay, VMGM:
		return &v.disc.Menu
	case VTSM, TitleDomain:
		if set := v.disc.TitleSets[vts]; set != nil {
			if domain == TitleDomain {
				return &set.Title
			}
			return &set.Menu
		}
	}
	return nil
}

func (v *VM) menuPGC(domain Domain, vts int, id MenuID) int {
	for i, pgc := range v.chains(domain, vts) {
		if pgc.EntryID == 0x80|byte(id) {
			return i + 1
		}
	}
	return 0
}

func (v *VM) titleNo(vts, local int) int {
	for i, t := range v.disc.Titles {
		if t.VTS == vts && t.Number == local {
			return i + 1
		}
	}
	return 0
}

func (v *VM) part(local, chapter int) Part {
	return v.titlePart(v.vts, local, chapter)
}

func (v *VM) titlePart(vts, local, chapter int) Part {
	if set := v.disc.TitleSets[vts]; set != nil {
		part := index(index(set.Parts, local), chapter)
		if pgc, _ := set.partEntry(part); pgc != nil {
			return part
		}
	}
	return Part{}
}

func (v *VM) setTitle(local int) {
	v.sprm[4], v.sprm[5] = uint16(v.titleNo(v.vts, local)), uint16(local)
}

func (v *VM) prepare(domain Domain, vts, n int) error {
	p := v.disc.FirstPlay
	if domain != FirstPlay || p == nil {
		p = index(v.chains(domain, vts), n)
	}
	if p == nil {
		return fmt.Errorf("dvd: PGC %d unavailable in domain %d VTS %d", n, domain, vts)
	}
	v.location = location{domain: domain, vts: vts, pgc: n, program: 1, cell: 1}
	v.current = p
	v.order = nil
	if domain == TitleDomain {
		if p.EntryID&128 != 0 && p.EntryID&127 != 0 && v.titleNo(vts, int(p.EntryID&127)) != 0 {
			v.setTitle(int(p.EntryID & 127))
		}
		v.sprm[6] = uint16(n)
	}
	return nil
}

func (v *VM) saveResume(cell int) {
	if v.domain != TitleDomain {
		return
	}
	r := &resumePoint{location: v.location, offset: v.offset, order: v.order, orderIndex: v.orderIndex}
	if cell != 0 {
		r.cell, r.offset = cell, 0
	}
	copy(r.regs[:], v.sprm[4:9])
	v.resume = r
}

func (v *VM) enterSystem(tr transition) (transition, error) {
	v.timer = time.Time{}
	vts := int(index(v.disc.Titles, int(v.sprm[4])).VTS)
	if v.vts != 0 {
		vts = v.vts
	}
	if tr.op == callSystem {
		v.saveResume(tr.c)
		if v.domain == TitleDomain {
			v.resume.offset = 0
		}
	}
	switch tr.a {
	case 0:
		return transition{op: enterPGC, a: 1}, v.prepare(FirstPlay, 0, 1)
	case 1, 3:
		n := tr.b
		if tr.a == 1 {
			n = v.menuPGC(VMGM, 0, MenuID(tr.b))
		}
		return transition{op: enterPGC, a: 1}, v.prepare(VMGM, 0, n)
	case 2:
		if tr.op == jumpSystem && tr.c != 0 {
			vts = tr.c
		}
		if vts == 0 {
			return transition{}, fmt.Errorf("dvd: VTS menu without a title set")
		}
		if err := v.prepare(VTSM, vts, v.menuPGC(VTSM, vts, MenuID(tr.b))); err != nil {
			return transition{}, err
		}
		local := tr.button
		if local == 0 {
			local = int(v.sprm[5])
		}
		if v.titleNo(vts, local) == 0 {
			local = 1
		}
		v.setTitle(local)
		return transition{op: enterPGC, a: 1}, nil
	}
	return transition{}, fmt.Errorf("dvd: invalid system space %d", tr.a)
}

func (v *VM) enterTitle(vts, local, chapter int) (transition, error) {
	if v.titleNo(vts, local) == 0 {
		return transition{}, fmt.Errorf("dvd: invalid VTS title %d/%d", vts, local)
	}
	part := v.titlePart(vts, local, chapter)
	if part.PGC == 0 || part.Program == 0 {
		return transition{}, fmt.Errorf("dvd: missing title part %d/%d/%d", vts, local, chapter)
	}
	if err := v.prepare(TitleDomain, vts, part.PGC); err != nil {
		return transition{}, err
	}
	v.timer = time.Time{}
	v.setTitle(local)
	v.sprm[7] = uint16(chapter)
	return transition{op: enterPGC, a: part.Program}, nil
}

func (v *VM) run(tr transition) error {
	budget := maxInstructions
	for tr.op != next {
		budget--
		if budget < 0 {
			return ErrLoop
		}
		var err error
		tr, err = v.step(tr, &budget)
		if err != nil {
			return err
		}
	}
	return nil
}

func (v *VM) step(tr transition, budget *int) (transition, error) {
	if tr.button != 0 && tr.op != resume && tr.op != jumpSystem {
		v.sprm[8] = uint16(tr.button) << 10
	}
	p := v.current
	switch tr.op {
	case exit:
		v.Stop()
	case jumpSystem, callSystem:
		return v.enterSystem(tr)
	case jumpTitle:
		t := index(v.disc.Titles, tr.a)
		return v.enterTitle(t.VTS, t.Number, 1)
	case jumpLocalTitle, jumpPart:
		return v.enterTitle(v.vts, tr.a, max(tr.b, 1))
	case resume:
		if v.resume == nil {
			return transition{op: exit}, nil
		}
		r := v.resume
		if err := v.prepare(r.domain, r.vts, r.pgc); err != nil {
			return transition{}, err
		}
		copy(v.sprm[4:9], r.regs[:])
		v.order, v.orderIndex = r.order, r.orderIndex
		if tr.button != 0 {
			v.sprm[8] = uint16(tr.button) << 10
		}
		cell := r.cell
		if cell == 0 {
			cell = int(index(v.current.Programs, r.program))
		}
		return transition{op: showCell, a: cell, b: 1}, nil
	case topPGC:
		return transition{op: enterPGC, a: 1}, nil
	case nextPGC, prevPGC, goUpPGC, linkPGC:
		n := tr.a
		switch tr.op {
		case nextPGC:
			n = p.Next
		case prevPGC:
			n = p.Previous
		case goUpPGC:
			n = p.GoUp
		}
		if n == 0 {
			return transition{op: exit}, nil
		}
		return transition{op: enterPGC, a: 1}, v.prepare(v.domain, v.vts, n)
	case enterPGC:
		v.cell, v.program, v.offset = 0, tr.a, 0
		next, err := v.execute(p.Pre, budget)
		if err != nil || next.op != 0 {
			return next, err
		}
		if len(p.Programs) == 0 {
			return transition{op: finishPGC}, nil
		}
		v.planPrograms(tr.a)
		program := tr.a
		if len(v.order) > 0 {
			program = v.order[0]
		}
		return transition{op: linkProgram, a: program}, nil
	case linkPart:
		part := v.part(int(v.sprm[5]), tr.a)
		if part.PGC == 0 || part.Program == 0 {
			return transition{}, fmt.Errorf("dvd: missing chapter %d", tr.a)
		}
		if part.PGC != v.pgc {
			if err := v.prepare(TitleDomain, v.vts, part.PGC); err != nil {
				return transition{}, err
			}
		}
		v.sprm[7] = uint16(tr.a)
		return transition{op: linkProgram, a: part.Program}, nil
	case topProgram, nextProgram, prevProgram, linkProgram:
		n := tr.a
		switch tr.op {
		case topProgram:
			n = v.program
		case nextProgram:
			n = v.program + 1
		case prevProgram:
			n = max(v.program-1, 1)
		}
		if n > len(p.Programs) {
			return transition{op: finishPGC}, nil
		}
		if n < 1 {
			return transition{}, fmt.Errorf("dvd: invalid program %d", n)
		}
		return transition{op: showCell, a: int(p.Programs[n-1])}, nil
	case topCell, nextCell, prevCell, linkCell:
		n := tr.a
		switch tr.op {
		case topCell:
			n = v.cell
		case nextCell:
			n = v.followingCell()
		case prevCell:
			n = v.cell
			for n > 1 && p.Cells[n-1].angleBlock() && p.Cells[n-1].blockMode() != 1 {
				n--
			}
			n = max(n-1, 1)
			for n > 1 && p.Cells[n-1].angleBlock() && p.Cells[n-1].blockMode() != 1 {
				n--
			}
		}
		return transition{op: showCell, a: n}, nil
	case showCell:
		if tr.a > len(p.Cells) {
			return transition{op: finishPGC}, nil
		}
		if tr.a < 1 {
			return transition{}, fmt.Errorf("dvd: invalid cell %d", tr.a)
		}
		v.present(tr.a, tr.b != 0)
	case finishCell:
		if cell := index(p.Cells, v.cell); cell.Command != 0 {
			cmd := index(p.CellCommands, int(cell.Command))
			next, err := v.execute([]Command{cmd}, budget)
			if err != nil || next.op != 0 {
				return next, err
			}
		}
		n := v.followingCell()
		if v.order != nil && (n > len(p.Cells) || v.programForCell(n) != v.program) {
			v.orderIndex++
			if v.orderIndex >= len(v.order) {
				return transition{op: finishPGC}, nil
			}
			return transition{op: linkProgram, a: v.order[v.orderIndex]}, nil
		}
		return transition{op: showCell, a: n}, nil
	case tailPGC, finishPGC:
		next, err := v.execute(p.Post, budget)
		if err != nil || next.op != 0 {
			return next, err
		}
		return transition{op: nextPGC}, nil
	}
	return transition{}, nil
}

// planPrograms stores only a non-sequential order. Sequential progression is
// driven by the program map so Link commands can redirect it naturally.
func (v *VM) planPrograms(start int) {
	n := len(v.current.Programs)
	_, mode := v.pgcPresentationMode()
	v.order, v.orderIndex = nil, 0
	if mode == 0 || start != 1 {
		return
	}
	count := int(mode & 127)
	if count == 0 {
		count = 1
	}
	if mode&128 != 0 {
		perm := v.rng.Perm(n)
		v.order = v.order[:0]
		for _, i := range perm[:min(n, count)] {
			v.order = append(v.order, i+1)
		}
		return
	}
	v.order = v.order[:0]
	for range count {
		v.order = append(v.order, v.rng.IntN(n)+1)
	}
}

func (v *VM) followingCell() int {
	n := v.cell + 1
	if index(v.current.Cells, v.cell).angleBlock() {
		for n <= len(v.current.Cells) && v.current.Cells[n-1].angleBlock() && v.current.Cells[n-1].blockMode() != 1 {
			n++
		}
	}
	return n
}

func (v *VM) programForCell(n int) int {
	program := 1
	for i, first := range v.current.Programs {
		if int(first) > n {
			break
		}
		program = i + 1
	}
	return program
}

func (v *VM) chapterForProgram(program int) int {
	var exact, before int
	set := v.disc.TitleSets[v.vts]
	if set == nil {
		return 0
	}
	for i, p := range index(set.Parts, int(v.sprm[5])) {
		if p.PGC == v.pgc {
			if p.Program == program {
				exact = i + 1
			}
			if p.Program < program {
				before = i + 1
			}
		}
	}
	if exact != 0 {
		return exact
	}
	if before != 0 {
		return before
	}
	return int(v.sprm[7])
}

func (v *VM) present(cell int, resuming bool) {
	if c := v.current.Cells[cell-1]; c.angleBlock() && c.blockMode() == 1 {
		n := cell
		for i := 1; i < int(v.sprm[3]) && n < len(v.current.Cells) && v.current.Cells[n-1].blockMode() != 3; i++ {
			next := v.current.Cells[n]
			if !next.angleBlock() || next.blockMode() == 1 {
				break
			}
			n++
		}
		if n-cell == max(0, int(v.sprm[3])-1) {
			cell = n
		}
	}
	v.cell, v.program, v.offset = cell, v.programForCell(cell), 0
	if resuming {
		v.offset = v.resume.offset
	}
	if v.domain == TitleDomain {
		v.sprm[7] = uint16(v.chapterForProgram(v.program))
	}
	v.serial++
	v.buttons = nil
	v.navUserOps = 0
	v.waitingStill = false
	v.deadline = time.Time{}
	if v.domain != TitleDomain {
		c := v.current.Cells[v.cell-1]
		v.deadline = v.now().Add(max(c.Duration-v.offset, 0))
	}
}

// dvdauthor's PGC pause option writes the hold in the program-mode byte.
// Keep the raw bytes visible on PGC; interpret the quirk only for discs whose
// VMGI provider identifies that authoring tool. A standard still takes precedence.
func (v *VM) pgcPresentationMode() (still, mode byte) {
	still, mode = v.current.Still, v.current.PlaybackMode
	if still == 0 && mode != 0 && strings.HasPrefix(strings.ToLower(v.disc.ProviderID), "dvdauthor ") {
		return mode, 0
	}
	return still, mode
}

// A PGC hold extends the last presented cell before its cell and post commands.
func (v *VM) stillDuration() time.Duration {
	if v.cell < 1 || v.cell > len(v.current.Cells) {
		return 0
	}
	cell := v.current.Cells[v.cell-1].Still
	var pgc byte
	last := v.followingCell() > len(v.current.Cells)
	if v.order != nil {
		n := v.followingCell()
		last = v.orderIndex == len(v.order)-1 && (n > len(v.current.Cells) || v.programForCell(n) != v.program)
	}
	if last {
		pgc, _ = v.pgcPresentationMode()
	}
	if cell == 255 || pgc == 255 {
		return -1
	}
	return (time.Duration(cell) + time.Duration(pgc)) * time.Second
}

func (v *VM) hold(duration time.Duration) {
	v.waitingStill = true
	v.deadline = time.Time{}
	if duration >= 0 {
		v.deadline = v.now().Add(duration)
	}
}

func (v *VM) endCell() error {
	if v.ended || v.current == nil {
		return nil
	}
	if v.waitingStill {
		v.waitingStill = false
		v.deadline = time.Time{}
		return v.run(transition{op: finishCell})
	}
	if duration := v.stillDuration(); duration != 0 {
		v.hold(duration)
		return nil
	}
	return v.run(transition{op: finishCell})
}

// PlaybackEnded is called by the client at the end of the presented title
// range. Menu video progresses through Advance using the authored duration.
func (v *VM) PlaybackEnded() error {
	if v.domain != TitleDomain || v.waitingStill {
		return nil
	}
	return v.endCell()
}

func (v *VM) Deadline() time.Time {
	if v.domain == TitleDomain && !v.timer.IsZero() && (v.deadline.IsZero() || v.timer.Before(v.deadline)) {
		return v.timer
	}
	return v.deadline
}

func (v *VM) Advance() error {
	if v.ended {
		return nil
	}
	now := v.now()
	if v.domain == TitleDomain && !v.timer.IsZero() && !v.timer.After(now) && (v.deadline.IsZero() || !v.deadline.Before(v.timer)) {
		v.timer = time.Time{}
		return v.run(transition{op: linkPGC, a: int(v.sprm[10])})
	}
	if !v.deadline.IsZero() && !v.deadline.After(now) {
		return v.endCell()
	}
	return nil
}

// SetPlaybackOffset records a position relative to the presented cell, used
// when the player opens a menu while a title is running.
func (v *VM) SetPlaybackOffset(offset time.Duration) {
	if v.domain == TitleDomain && v.current != nil {
		v.offset = min(max(offset, 0), index(v.current.Cells, v.cell).Duration)
	}
}

func (v *VM) OpenMenu(id MenuID) error {
	if id == TitleMenu {
		return v.openTopMenu(nil)
	}
	if v.ended || !v.started || id < RootMenu || id > ChapterMenu || v.prohibited(uopTitleMenu<<uint(id-TitleMenu)) {
		return nil
	}
	vts := v.menuVTS()
	if v.menuPGC(VTSM, vts, id) == 0 {
		return nil
	}
	v.saveResume(0)
	return v.run(transition{op: jumpSystem, a: 2, b: int(id), c: vts})
}

func (v *VM) menuVTS() int {
	if v.vts != 0 {
		return v.vts
	}
	return index(v.disc.Titles, int(v.sprm[4])).VTS
}

func (v *VM) position(p *PGC, cell int) time.Duration {
	var t time.Duration
	for i, c := range p.Cells[:min(max(0, cell-1), len(p.Cells))] {
		if c.angleBlock() && c.blockMode() != 1 {
			continue
		}
		if c.angleBlock() && cell <= len(p.Cells) && p.Cells[cell-1].angleBlock() {
			// Entries of the current angle block represent the same time.
			within := true
			for _, prev := range p.Cells[i+1 : cell-1] {
				if !prev.angleBlock() || prev.blockMode() == 1 {
					within = false
					break
				}
			}
			if within && p.Cells[cell-1].blockMode() != 1 {
				continue
			}
		}
		t += c.Duration
	}
	return t
}

func (v *VM) State() Presentation {
	if v.ended || v.current == nil {
		return Presentation{Ended: v.ended}
	}
	p := v.current
	info := v.domainInfo(v.domain, v.vts)
	c := index(p.Cells, v.cell)
	stillDuration := v.stillDuration()
	still := byte(min(stillDuration/time.Second, 254))
	if stillDuration < 0 {
		still = 255
	}
	s := Presentation{
		Domain: v.domain, VTS: v.vts, PGC: v.pgc, Program: v.program, Cell: v.cell,
		Video: info.Streams.Video, Palette: p.Palette, Sectors: c.CellAddress, VOBUs: info.VOBUs,
		Duration: c.Duration, Offset: v.offset, PGCPosition: v.position(p, v.cell), Still: still, WaitingStill: v.waitingStill,
		Button: int(v.sprm[8] >> 10), Buttons: append([]Button(nil), v.buttons...),
		Audio: v.sprm[1], Subpicture: v.sprm[2], Angle: v.sprm[3], Serial: v.serial,
		RootMenu: v.menuPGC(VTSM, v.menuVTS(), RootMenu) != 0 && !v.prohibited(uopTitleMenu<<uint(RootMenu-TitleMenu)),
	}
	if v.domain == TitleDomain {
		s.Title, s.Chapter = int(v.sprm[4]), int(v.sprm[7])
		t := index(v.disc.Titles, s.Title)
		s.Chapters = int(t.Chapters)
		s.TitlePosition = v.titlePosition(t.Number, s.PGCPosition)
	}
	return s
}

func (v *VM) titlePosition(local int, pgcPosition time.Duration) time.Duration {
	number := v.cell
	// Alternate angles share the title position of the block's first cell.
	for number > 1 {
		cell := v.current.Cells[number-1]
		if !cell.angleBlock() || cell.blockMode() == 1 || !v.current.Cells[number-2].angleBlock() {
			break
		}
		number--
	}
	var end time.Duration
	inChain := false
	for cell := range titleCells(v.disc.TitleSets[v.vts], local) {
		if cell.pgc == v.pgc {
			inChain = true
			if cell.number >= number {
				return cell.start
			}
		} else if inChain {
			return end
		}
		end = cell.start + cell.Duration
	}
	if inChain {
		return end
	}
	return end + pgcPosition
}
