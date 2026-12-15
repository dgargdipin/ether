package core

import (
	"fmt"
	"time"
)

const RowSourceSeasonal = "seasonal"
const MaxSeasonalOffset = 365

// SeasonalConfig lists holidays in tie-breaking order.
type SeasonalConfig struct {
	Holidays []SeasonalHoliday `json:"holidays"`
}

type SeasonalHoliday struct {
	ID         string `json:"id"`
	Enabled    bool   `json:"enabled"`
	DaysBefore int    `json:"daysBefore,omitempty"`
	DaysAfter  int    `json:"daysAfter,omitempty"`
	// Empty uses the built-in template for this holiday, if available.
	CollectionID string `json:"collectionId,omitempty"`
}

type SeasonalOption struct {
	ID               string `json:"id"`
	HasDefault       bool   `json:"hasDefault"`
	EnabledByDefault bool   `json:"enabledByDefault"`
}

func SeasonalTemplate(id string) string {
	switch id {
	case HolidayChristmas, HolidayNewYear, HolidayHalloween, HolidayValentines, HolidayEaster:
		return "seasonal-" + id
	case HolidayThanksgivingCA, HolidayThanksgivingUS:
		return "seasonal-thanksgiving"
	}
	return ""
}

func SeasonalOptions(region string) []SeasonalOption {
	thanksgiving := HolidayThanksgivingUS
	if region == "CA" {
		thanksgiving = HolidayThanksgivingCA
	}
	out := make([]SeasonalOption, 0, len(Holidays))
	for _, h := range Holidays {
		hasDefault := SeasonalTemplate(h.ID) != ""
		out = append(out, SeasonalOption{h.ID, hasDefault, hasDefault &&
			(h.ID == thanksgiving || h.ID != HolidayThanksgivingUS && h.ID != HolidayThanksgivingCA)})
	}
	return out
}

func DefaultSeasonal(region string) *SeasonalConfig {
	cfg := &SeasonalConfig{Holidays: []SeasonalHoliday{}}
	for _, option := range SeasonalOptions(region) {
		cfg.Holidays = append(cfg.Holidays, SeasonalHoliday{ID: option.ID, Enabled: option.EnabledByDefault})
	}
	return cfg
}

func (s *SeasonalConfig) Validate() error {
	if s == nil {
		return nil
	}
	if len(s.Holidays) > len(Holidays) {
		return fmt.Errorf("choose each holiday only once")
	}
	seen := make(map[string]bool, len(s.Holidays))
	for _, h := range s.Holidays {
		if !ValidHoliday(h.ID) || seen[h.ID] {
			return fmt.Errorf("unknown or repeated holiday %q", h.ID)
		}
		seen[h.ID] = true
		if h.DaysBefore < 0 || h.DaysBefore > MaxSeasonalOffset || h.DaysAfter < 0 || h.DaysAfter > MaxSeasonalOffset {
			return fmt.Errorf("choose 0 to %d days for %s", MaxSeasonalOffset, h.ID)
		}
		if len(h.CollectionID) > 200 {
			return fmt.Errorf("invalid collection for %s", h.ID)
		}
		if h.Enabled && h.CollectionID == "" && SeasonalTemplate(h.ID) == "" {
			return fmt.Errorf("choose a collection for %s", h.ID)
		}
	}
	return nil
}

// Active selects the latest starting extended window on the server's local
// day. Equal starts retain the first holiday in the saved list.
func (s *SeasonalConfig) Active(now time.Time) SeasonalHoliday {
	var active SeasonalHoliday
	if s == nil {
		return active
	}
	day := civil(now)
	var latest civilDate
	for _, h := range s.Holidays {
		if !h.Enabled {
			continue
		}
		start := holidayStart(h.ID, day, h.DaysBefore, h.DaysAfter)
		if latest.before(start) {
			latest, active = start, h
		}
	}
	return active
}
