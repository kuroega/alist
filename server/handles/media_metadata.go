package handles

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

const (
	mediaMetadataRequestLimit = 8 << 20
	mediaMetadataPayloadLimit = 512 << 10
	mediaMetadataKeyLimit     = 512
	mediaMetadataEntryLimit   = 1000
)

var (
	mediaMetadataKind     = regexp.MustCompile(`^[a-z0-9._-]{1,32}$`)
	mediaMetadataLanguage = regexp.MustCompile(`^[A-Za-z0-9-]{1,16}$`)
)

// mediaMetadataSaves lets one save at a time compare revisions and write.
var mediaMetadataSaves struct {
	sync.Mutex
	last int64
}

type mediaMetadataScope struct {
	Kind     string `json:"kind"`
	Language string `json:"language"`
}

type mediaMetadataEntry struct {
	Revision int64           `json:"revision"`
	Payload  json.RawMessage `json:"payload"`
}

func (s mediaMetadataScope) id(key string) string {
	sum := sha256.Sum256([]byte(s.Kind + "\x00" + s.Language + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

// ids maps the ID of every key to the key.
func (s mediaMetadataScope) ids(keys []string) (map[string]string, error) {
	if !mediaMetadataKind.MatchString(s.Kind) || !mediaMetadataLanguage.MatchString(s.Language) {
		return nil, fmt.Errorf("invalid kind or language")
	}
	if len(keys) > mediaMetadataEntryLimit {
		return nil, fmt.Errorf("more than %d entries", mediaMetadataEntryLimit)
	}
	ids := make(map[string]string, len(keys))
	for _, key := range keys {
		if key == "" || len(key) > mediaMetadataKeyLimit {
			return nil, fmt.Errorf("invalid key")
		}
		ids[s.id(key)] = key
	}
	return ids, nil
}

func mapKeys[Value any](m map[string]Value) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func bindMediaMetadata(c *gin.Context, req any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, mediaMetadataRequestLimit)
	if err := c.ShouldBindJSON(req); err != nil {
		common.ErrorResp(c, err, 400)
		return false
	}
	return true
}

// GetMediaMetadata returns the entries the client names and doesn't have yet.
// It never lists keys, because they are titles from folders that other users
// may not be allowed to see.
func GetMediaMetadata(c *gin.Context) {
	var req struct {
		mediaMetadataScope
		// Known holds the revision the client has of each key, or 0.
		Known map[string]int64 `json:"known"`
	}
	if !bindMediaMetadata(c, &req) {
		return
	}
	ids, err := req.ids(mapKeys(req.Known))
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	stored, err := db.GetMediaMetadata(mapKeys(ids))
	if err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	entries := make(map[string]mediaMetadataEntry)
	for _, entry := range stored {
		key := ids[entry.ID]
		delete(ids, entry.ID)
		// Not "newer": the store may have been cleared or replaced since.
		if req.Known[key] != entry.Revision {
			entries[key] = mediaMetadataEntry{Revision: entry.Revision, Payload: json.RawMessage(entry.Payload)}
		}
	}
	missing := make([]string, 0, len(ids))
	for _, key := range ids {
		missing = append(missing, key)
	}
	sort.Strings(missing)
	common.SuccessResp(c, gin.H{"entries": entries, "missing": missing})
}

// SaveMediaMetadata stores entries. An entry another client changed since the
// revision this one is based on is left alone and returned as a conflict,
// unless the request forces it.
func SaveMediaMetadata(c *gin.Context) {
	var req struct {
		mediaMetadataScope
		Force   bool `json:"force"`
		Entries map[string]struct {
			// Base is the revision the client's change replaces, or 0.
			Base    int64           `json:"base"`
			Payload json.RawMessage `json:"payload"`
		} `json:"entries"`
	}
	if !bindMediaMetadata(c, &req) {
		return
	}
	ids, err := req.ids(mapKeys(req.Entries))
	if err != nil {
		common.ErrorResp(c, err, 400)
		return
	}
	for _, entry := range req.Entries {
		if len(entry.Payload) == 0 || string(entry.Payload) == "null" || len(entry.Payload) > mediaMetadataPayloadLimit {
			common.ErrorStrResp(c, "invalid payload", 400)
			return
		}
	}

	mediaMetadataSaves.Lock()
	defer mediaMetadataSaves.Unlock()
	conflicts := make(map[string]mediaMetadataEntry)
	if !req.Force {
		stored, err := db.GetMediaMetadata(mapKeys(ids))
		if err != nil {
			common.ErrorResp(c, err, 500, true)
			return
		}
		for _, entry := range stored {
			if key := ids[entry.ID]; req.Entries[key].Base != entry.Revision {
				conflicts[key] = mediaMetadataEntry{Revision: entry.Revision, Payload: json.RawMessage(entry.Payload)}
				delete(ids, entry.ID)
			}
		}
	}
	revision := max(time.Now().UnixMicro(), mediaMetadataSaves.last+1)
	mediaMetadataSaves.last = revision
	entries := make([]model.MediaMetadata, 0, len(ids))
	for id, key := range ids {
		entries = append(entries, model.MediaMetadata{
			ID: id, Kind: req.Kind, Language: req.Language, Key: key,
			Revision: revision, Payload: string(req.Entries[key].Payload),
		})
	}
	if err := db.SaveMediaMetadata(entries); err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	common.SuccessResp(c, gin.H{"revision": revision, "conflicts": conflicts})
}

// ClearMediaMetadata removes everything clients saved, in every language.
func ClearMediaMetadata(c *gin.Context) {
	mediaMetadataSaves.Lock()
	defer mediaMetadataSaves.Unlock()
	removed, err := db.ClearMediaMetadata()
	if err != nil {
		common.ErrorResp(c, err, 500, true)
		return
	}
	common.SuccessResp(c, gin.H{"removed": removed})
}
