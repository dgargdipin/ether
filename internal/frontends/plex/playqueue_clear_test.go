package plex

import (
	"fmt"
	"net/http"
	"testing"
)

func TestPlayQueueClearThenUnshuffleKeepsSelection(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	js := map[string]string{"Accept": "application/json"}
	rec := f.request(t, http.MethodPost, "/playQueues?type=video&uri="+urlEsc("server://0123456789abcdef0123456789abcdef01234567/com.plexapp.plugins.library/library/metadata/"+bbS1.Key.String()), js)
	mc := decodeJSON(t, rec)
	id := fmt.Sprint(int64(mc["playQueueID"].(float64)))
	rec = f.request(t, http.MethodPut, "/playQueues/"+id+"/shuffle", js)
	if rec.Code != http.StatusOK {
		t.Fatalf("shuffle %d", rec.Code)
	}
	rec = f.request(t, http.MethodPut, "/playQueues/"+id+"?uri="+urlEsc("/library/metadata/"+fightClub.Key.String()), js)
	if rec.Code != http.StatusOK || decodeJSON(t, rec)["playQueueLastAddedItemID"] == nil {
		t.Fatalf("append before clear: %d %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, http.MethodDelete, "/playQueues/"+id+"/items", js)
	if rec.Code != http.StatusOK || decodeJSON(t, rec)["playQueueLastAddedItemID"] != nil {
		t.Fatalf("clear %d %s", rec.Code, rec.Body.String())
	}
	rec = f.request(t, http.MethodPut, "/playQueues/"+id+"/unshuffle", js)
	if rec.Code != http.StatusOK {
		t.Fatalf("unshuffle %d", rec.Code)
	}
	mc = decodeJSON(t, rec)
	md, _ := mc["Metadata"].([]any)
	if len(md) != 1 || mc["playQueueSelectedItemID"] == nil {
		t.Fatalf("unshuffle after clear dropped the playing item: items=%d selected=%v", len(md), mc["playQueueSelectedItemID"])
	}
}
