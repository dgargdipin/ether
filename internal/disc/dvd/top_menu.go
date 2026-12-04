package dvd

import (
	"errors"
	"time"
)

// A VM can resolve authored commands from the IFO. The engine supplies a
// probe for the button data, which lives separately in the menu VOB.
type menuProbe func(Presentation) (bool, error)

func (v *VM) titleMenu() transition {
	if n := v.menuPGC(VMGM, 0, TitleMenu); n != 0 {
		return transition{op: jumpSystem, a: 3, b: n}
	}
	return transition{}
}

func rootMenu(title Title) transition {
	return transition{op: jumpSystem, a: 2, b: int(RootMenu), c: title.VTS, button: title.Number}
}

func (v *VM) mainRootMenu() transition {
	var main Title
	var longest time.Duration
	for _, title := range v.disc.Titles {
		set := v.disc.TitleSets[title.VTS]
		if set == nil {
			continue
		}
		var duration time.Duration
		seen := make(map[int]bool)
		for _, part := range index(set.Parts, title.Number) {
			if pgc := index(set.Chains, part.PGC); pgc != nil && !seen[part.PGC] {
				duration += pgc.Duration
				seen[part.PGC] = true
			}
		}
		if main.VTS == 0 || duration > longest {
			main, longest = title, duration
		}
	}
	if v.menuPGC(VTSM, main.VTS, RootMenu) != 0 {
		return rootMenu(main)
	}
	return transition{}
}

func (v *VM) openTopMenu(probe menuProbe) error {
	// During title playback, Vela's Top Menu action opens the disc's
	// main menu even when the authored DVD Title Menu call is masked.
	if !v.started || v.ended || (v.domain != TitleDomain && v.prohibited(uopTitleMenu)) {
		return nil
	}
	menu, err := v.findTopMenu(probe)
	if menu != nil {
		*v = *menu
	}
	return err
}

func (v *VM) findTopMenu(probe menuProbe) (*VM, error) {
	var probeErr error
	try := func(candidate VM, startErr error, followTitles bool) *VM {
		if startErr != nil {
			return nil
		}
		// Skip buttonless cells and holds without waiting for authored video.
		// Each command list also has the VM's own instruction budget.
		for range 64 {
			if candidate.ended || candidate.cell == 0 {
				break
			}
			if candidate.domain == TitleDomain {
				if !followTitles {
					break
				}
			} else {
				if probe == nil {
					return &candidate
				}
				hasButtons, err := probe(candidate.State())
				if err != nil {
					probeErr = errors.Join(probeErr, err)
					break
				}
				if hasButtons {
					return &candidate
				}
			}
			if err := candidate.run(transition{op: finishCell}); err != nil {
				break
			}
		}
		return nil
	}
	direct := func(target transition) *VM {
		if target.op == next {
			return nil
		}
		candidate := *v
		candidate.saveResume(0)
		err := candidate.run(target)
		return try(candidate, err, false)
	}
	if menu := direct(v.titleMenu()); menu != nil {
		return menu, nil
	}
	main := v.mainRootMenu()
	if menu := direct(main); menu != nil {
		return menu, nil
	}

	candidate := *v
	candidate.saveResume(0)
	resume := candidate.resume
	candidate.reset()
	candidate.serial, candidate.resume = v.serial, resume
	err := candidate.startFirstPlay()
	if menu := try(candidate, err, true); menu != nil {
		return menu, nil
	}
	seen := map[int]bool{main.c: true}
	for _, title := range v.disc.Titles {
		if seen[title.VTS] {
			continue
		}
		seen[title.VTS] = true
		if v.menuPGC(VTSM, title.VTS, RootMenu) != 0 {
			if menu := direct(rootMenu(title)); menu != nil {
				return menu, nil
			}
		}
	}

	return nil, probeErr
}
