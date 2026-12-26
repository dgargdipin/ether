package pluginitems

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A shelf program is the part of a viewer's policy that follows from the
// catalogue alone: the items the policy can ever admit. Everything that
// moves without a catalogue write stays out of it: release dates against the
// clock, hidden titles, recording copies and the viewer's own history. Browse
// applies the viewer's complete predicate to every row it returns, so the
// program only has to be a superset of it. An index that is behind can show
// too little for a moment and can never show a title the policy hides.
type shelfProgram struct {
	hash       string
	where      string
	args       []any
	labels     shelfLabelProgram
	collection int64
	encoded    string
}

type shelfProgramArguments struct {
	Policy []any
	Labels shelfLabelProgram
}

func shelfStaticProgram(d store.Dialect, rank TitleRankPolicy) shelfProgram {
	movieLevels := rank.LevelTypes[core.TypeMovie]
	digital := rank.Viewer.DigitalOnly && len(movieLevels) != 0
	viewer := &rank.Viewer
	viewer.Rules = viewer.Rules.PluginShelfStatic()
	labels := shelfLabelPolicy(rank)
	viewer.Movie.IncludeCollectionNames = nil
	viewer.Show.IncludeCollectionNames = nil
	viewer.HiddenKeys = nil
	viewer.RecordingViewer = 0
	viewer.DigitalOnly, viewer.AllowUpcoming = false, false
	viewer.ReleaseCutoff, viewer.Now = 0, 0
	rank.ProbeGenreByItem = true
	rank.SaferPlexRating = false
	pg := d == store.Postgres
	where, args := rank.predicate(d, pluginRatingKeySQL("i.seq"),
		positiveRankField(pg, []string{"popularity", "fans", "listeners"}, false),
		positiveRankField(pg, rank.DurationFields(), true))
	if library, bind := compiledKindPolicySQL(rank.Decl, rank.LibraryPolicy.PluginShelfStatic(), d, false, 0); library != "1=1" {
		where = "(" + where + ") AND (" + library + ")"
		args = append(args, bind...)
	}
	if rank.CollectionID > 0 {
		scope, bind := compiledKindPolicySQL(rank.Decl, rank.ScopePolicy.PluginShelfStatic(), d, false, 0)
		where = "(" + where + ") AND (" + scope + ")"
		args = append(args, bind...)
	}
	if digital {
		// A viewer limited to digital releases never sees an undated
		// movie, whatever the date is today.
		movie := "1=1"
		if len(movieLevels) != 1 || movieLevels[0] != "" {
			names := make([]string, len(movieLevels))
			for i, level := range movieLevels {
				names[i] = sqlString(level)
			}
			movie = "i.level IN (" + strings.Join(names, ",") + ")"
		}
		where = "(" + where + ") AND (i.released>0 OR NOT (" + movie + "))"
	}
	p := shelfProgram{where: where, args: args, labels: labels, collection: rank.CollectionID}
	raw, _ := json.Marshal(shelfProgramArguments{p.args, p.labels})
	p.encoded = string(raw)
	sum := sha256.Sum256([]byte(p.where + "\x00" + strconv.FormatInt(p.collection, 10) + "\x00" + p.encoded))
	p.hash = hex.EncodeToString(sum[:])
	return p
}

// decode restores the arguments a writer binds from the stored program.
func (p *shelfProgram) decode() error {
	dec := json.NewDecoder(bytes.NewBufferString(p.encoded))
	dec.UseNumber()
	var arguments shelfProgramArguments
	if err := dec.Decode(&arguments); err != nil {
		return err
	}
	p.args, p.labels = arguments.Policy, arguments.Labels
	return shelfSQLNumbers(p.args)
}

func shelfSQLNumbers(args []any) error {
	for i, arg := range args {
		n, ok := arg.(json.Number)
		if !ok {
			continue
		}
		if v, err := n.Int64(); err == nil {
			args[i] = v
			continue
		}
		v, err := n.Float64()
		if err != nil {
			return err
		}
		args[i] = v
	}
	return nil
}
