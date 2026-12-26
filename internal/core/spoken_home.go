package core

type SpokenHomeBook struct {
	Count  int
	Viewed int
	Tracks map[RatingKey]SpokenHomeSpan
}

// SpokenHomeSpan contains the stored endpoints in nanoseconds.
type SpokenHomeSpan struct {
	Start, End, Total int64
}
