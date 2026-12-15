package langfeat

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

type subtitleOperation string

const (
	translateSubtitle subtitleOperation = "translate"
	transcribeAudio   subtitleOperation = "transcribe"
)

type subtitleRequest struct {
	Operation subtitleOperation
	Title     core.RatingKey
	Revision  string
	Language  string
	Style     string
}

func newSubtitleRequest(op subtitleOperation, title core.RatingKey, revision, lang, style string) subtitleRequest {
	return subtitleRequest{op, title, revision, langtag.Normalize(lang), style}
}

func (r subtitleRequest) digest() [32]byte {
	raw, _ := json.Marshal(r)
	return sha256.Sum256(raw)
}

// Offers fit in the integer range clients can represent exactly in JSON.
func (r subtitleRequest) offerID() int64 {
	sum := r.digest()
	base := translationOfferBase
	if r.Operation == transcribeAudio {
		base = transcriptionOfferBase
	}
	return base + int64(binary.BigEndian.Uint64(sum[:8])&uint64(subtitleOfferMask))
}

func (r subtitleRequest) fileID() int64 {
	sum := r.digest()
	// Negative IDs keep generated files out of the provider namespace.
	return int64(binary.BigEndian.Uint64(sum[:8]) | (1 << 63))
}

func (r subtitleRequest) withTextRevision(origin, from, text string) (subtitleRequest, error) {
	cues, err := subtitles.ParseCues(text)
	if err != nil {
		return r, err
	}
	raw, _ := json.Marshal([3]string{origin, from, subtitles.RenderSRT(cues)})
	sum := sha256.Sum256(raw)
	r.Revision = hex.EncodeToString(sum[:])
	return r, nil
}
