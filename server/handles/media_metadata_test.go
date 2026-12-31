package handles

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type mediaMetadataReply struct {
	Code int `json:"code"`
	Data struct {
		Entries   map[string]mediaMetadataEntry `json:"entries"`
		Conflicts map[string]mediaMetadataEntry `json:"conflicts"`
		Missing   []string                      `json:"missing"`
		Revision  int64                         `json:"revision"`
		Removed   int64                         `json:"removed"`
	} `json:"data"`
}

func mediaMetadataCaller(t *testing.T) func(target, body string) mediaMetadataReply {
	t.Helper()
	gin.SetMode(gin.TestMode)
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(database)
	r := gin.New()
	r.POST("/get", GetMediaMetadata)
	r.POST("/save", SaveMediaMetadata)
	r.POST("/clear", ClearMediaMetadata)
	return func(target, body string) mediaMetadataReply {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, target, strings.NewReader(body)))
		var reply mediaMetadataReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatalf("reply %q: %v", w.Body.String(), err)
		}
		return reply
	}
}

func TestMediaMetadataReturnsOnlyWhatTheClientLacks(t *testing.T) {
	call := mediaMetadataCaller(t)
	saved := call("/save", `{"kind":"match.v2","language":"zh-TW","entries":{
		"show|dark":{"payload":{"tmdbID":70523,"title":"闇"}},
		"movie|pokémon|":{"payload":{"tmdbID":1}},
		"movie|pokemon|":{"payload":{"tmdbID":2}}}}`)
	if saved.Code != 200 || saved.Data.Revision == 0 || len(saved.Data.Conflicts) != 0 {
		t.Fatalf("save: %+v", saved)
	}

	got := call("/get", `{"kind":"match.v2","language":"zh-TW","known":{"show|dark":0,"movie|pokémon|":0,"movie|pokemon|":0,"show|b":0,"show|a":7}}`)
	if payload := string(got.Data.Entries["show|dark"].Payload); payload != `{"tmdbID":70523,"title":"闇"}` {
		t.Errorf("payload = %s", payload)
	}
	if string(got.Data.Entries["movie|pokémon|"].Payload) == string(got.Data.Entries["movie|pokemon|"].Payload) {
		t.Error("keys that differ only in an accent share an entry")
	}
	if !reflect.DeepEqual(got.Data.Missing, []string{"show|a", "show|b"}) {
		t.Errorf("missing = %v", got.Data.Missing)
	}

	got = call("/get", fmt.Sprintf(`{"kind":"match.v2","language":"zh-TW","known":{"show|dark":%d}}`, saved.Data.Revision))
	if len(got.Data.Entries) != 0 || len(got.Data.Missing) != 0 {
		t.Errorf("an entry the client already has came back: %+v", got.Data)
	}
	for _, scope := range []string{`"kind":"match.v3","language":"zh-TW"`, `"kind":"match.v2","language":"en-US"`} {
		if got = call("/get", `{`+scope+`,"known":{"show|dark":0}}`); len(got.Data.Missing) != 1 {
			t.Errorf("%s shares entries with another kind or language", scope)
		}
	}
}

func TestMediaMetadataSaveKeepsAnotherClientsChange(t *testing.T) {
	call := mediaMetadataCaller(t)
	save := func(id int, base int64, force bool) mediaMetadataReply {
		t.Helper()
		return call("/save", fmt.Sprintf(`{"kind":"match.v2","language":"en-US","force":%t,"entries":{"show|dark":{"base":%d,"payload":{"id":%d}}}}`, force, base, id))
	}
	stored := func() string {
		t.Helper()
		return string(call("/get", `{"kind":"match.v2","language":"en-US","known":{"show|dark":0}}`).Data.Entries["show|dark"].Payload)
	}

	first := save(1, 0, false).Data.Revision
	if second := save(2, first, false).Data; second.Revision <= first || len(second.Conflicts) != 0 || stored() != `{"id":2}` {
		t.Fatalf("a change based on the stored revision: %+v, stored %s", second, stored())
	}
	stale := save(3, first, false).Data
	if string(stale.Conflicts["show|dark"].Payload) != `{"id":2}` || stored() != `{"id":2}` {
		t.Fatalf("a change based on an old revision: %+v, stored %s", stale, stored())
	}
	if forced := save(4, 0, true).Data; len(forced.Conflicts) != 0 || stored() != `{"id":4}` {
		t.Fatalf("a forced change: %+v, stored %s", forced, stored())
	}
}

func TestMediaMetadataClearRemovesEverything(t *testing.T) {
	call := mediaMetadataCaller(t)
	old := call("/save", `{"kind":"match.v2","language":"en-US","entries":{"show|dark":{"payload":{"id":1}}}}`).Data.Revision
	call("/save", `{"kind":"movie.v1","language":"zh-TW","entries":{"157336":{"payload":{"id":157336}}}}`)
	if removed := call("/clear", "").Data.Removed; removed != 2 {
		t.Fatalf("removed = %d", removed)
	}
	// A client that still has the old copy learns that it's gone, and can save anew.
	got := call("/get", fmt.Sprintf(`{"kind":"match.v2","language":"en-US","known":{"show|dark":%d}}`, old))
	if len(got.Data.Missing) != 1 {
		t.Fatalf("after clearing: %+v", got.Data)
	}
	again := call("/save", fmt.Sprintf(`{"kind":"match.v2","language":"en-US","entries":{"show|dark":{"base":%d,"payload":{"id":2}}}}`, old))
	if len(again.Data.Conflicts) != 0 || again.Data.Revision <= old {
		t.Fatalf("saving after clearing: %+v", again.Data)
	}
}

func TestMediaMetadataHandlesAWholeLibrary(t *testing.T) {
	call := mediaMetadataCaller(t)
	entries := make([]string, mediaMetadataEntryLimit)
	known := make([]string, mediaMetadataEntryLimit)
	for i := range entries {
		entries[i] = fmt.Sprintf(`"movie|%d|":{"payload":{"id":%d}}`, i, i)
		known[i] = fmt.Sprintf(`"movie|%d|":0`, i)
	}
	if reply := call("/save", `{"kind":"match.v2","language":"en-US","entries":{`+strings.Join(entries, ",")+`}}`); reply.Code != 200 {
		t.Fatalf("save: %d", reply.Code)
	}
	got := call("/get", `{"kind":"match.v2","language":"en-US","known":{`+strings.Join(known, ",")+`}}`)
	if len(got.Data.Entries) != mediaMetadataEntryLimit || string(got.Data.Entries["movie|999|"].Payload) != `{"id":999}` {
		t.Fatalf("got %d entries", len(got.Data.Entries))
	}
}

func TestMediaMetadataRejectsBadRequests(t *testing.T) {
	call := mediaMetadataCaller(t)
	long := strings.Repeat("k", mediaMetadataKeyLimit+1)
	many := make([]string, mediaMetadataEntryLimit+1)
	for i := range many {
		many[i] = fmt.Sprintf(`"%d":0`, i)
	}
	for name, request := range map[string][2]string{
		"no kind":       {"/get", `{"language":"en-US","known":{"a":0}}`},
		"bad kind":      {"/get", `{"kind":"Match 2","language":"en-US","known":{"a":0}}`},
		"bad language":  {"/get", `{"kind":"match","language":"../en","known":{"a":0}}`},
		"empty key":     {"/get", `{"kind":"match","language":"en-US","known":{"":0}}`},
		"long key":      {"/get", `{"kind":"match","language":"en-US","known":{"` + long + `":0}}`},
		"too many keys": {"/get", `{"kind":"match","language":"en-US","known":{` + strings.Join(many, ",") + `}}`},
		"no payload":    {"/save", `{"kind":"match","language":"en-US","entries":{"a":{"base":0}}}`},
		"null payload":  {"/save", `{"kind":"match","language":"en-US","entries":{"a":{"payload":null}}}`},
		"large payload": {"/save", `{"kind":"match","language":"en-US","entries":{"a":{"payload":"` + strings.Repeat("x", mediaMetadataPayloadLimit) + `"}}}`},
		"large request": {"/save", `{"kind":"match","language":"en-US","x":"` + strings.Repeat("x", mediaMetadataRequestLimit) + `"}`},
	} {
		if reply := call(request[0], request[1]); reply.Code != 400 {
			t.Errorf("%s: code %d", name, reply.Code)
		}
	}
}
