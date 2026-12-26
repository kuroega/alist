package handles

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/gin-gonic/gin"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func subtitleRouter(t *testing.T, upstream http.HandlerFunc, keys map[string]string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	conf.Conf = conf.DefaultConfig()
	database, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(database)
	op.SettingCacheUpdate()
	t.Cleanup(op.SettingCacheUpdate)
	for key, value := range keys {
		if err := op.SaveSettingItem(&model.SettingItem{Key: key, Value: value, Type: conf.TypeString, Group: model.GLOBAL, Flag: model.PRIVATE}); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	original := subtitleServices
	subtitleServices = append([]subtitleService(nil), original...)
	for i := range subtitleServices {
		if quota := subtitleServices[i].quota; quota != nil {
			subtitleServices[i].quota = &subtitleQuota{perMinute: quota.perMinute, reserved: quota.reserved}
		}
		subtitleServices[i].baseURL = server.URL + "/" + subtitleServices[i].name
	}
	subtitleReplies = subtitleReplyCache{}
	t.Cleanup(func() { subtitleServices = original })

	r := gin.New()
	r.GET("/services", SubtitleServices)
	r.GET("/assrt/search", SubtitleCall("assrt", "/sub/search"))
	r.GET("/assrt/file", AssrtFile)
	r.GET("/open/search", SubtitleCall("opensubtitles", "/subtitles"))
	r.POST("/open/download", SubtitleCall("opensubtitles", "/download"))
	return r
}

func subtitleReply(t *testing.T, r http.Handler, method, target, body string) (int, map[string]any, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
	var reply struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
		t.Fatalf("reply %q: %v", w.Body.String(), err)
	}
	return reply.Code, reply.Data, w.Body.String()
}

func TestSubtitleServicesNamesConfiguredServicesOnly(t *testing.T) {
	r := subtitleRouter(t, nil, map[string]string{conf.AssrtToken: "secret-token", conf.OpenSubtitlesAPIKey: "  "})
	_, data, raw := subtitleReply(t, r, http.MethodGet, "/services", "")
	if names, _ := data["services"].([]any); len(names) != 1 || names[0] != "assrt" {
		t.Fatalf("services = %v", data)
	}
	if strings.Contains(raw, "secret-token") {
		t.Fatal("the reply exposes the key")
	}
	if public := op.GetPublicSettingsMap(); public[conf.AssrtToken] != "" {
		t.Fatal("public settings expose the key")
	}
}

func TestSubtitleCallAddsTheKeyAndKeepsTheServicesReply(t *testing.T) {
	r := subtitleRouter(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/assrt/sub/search":
			if req.Header.Get("Authorization") != "Bearer secret-token" || req.URL.RawQuery != "filelist=1&q=Dark+S01E03" {
				t.Errorf("assrt request: %v %q", req.Header, req.URL.RawQuery)
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":20001}`))
		case "/opensubtitles/download":
			body, _ := io.ReadAll(req.Body)
			if req.Header.Get("Api-Key") != "secret-key" || string(body) != `{"file_id":7}` {
				t.Errorf("download request: %v %q", req.Header, body)
			}
			if req.Header.Get("Authorization") != "" {
				t.Error("the AList login token reached the subtitle service")
			}
			_, _ = w.Write([]byte(`{"link":"https://files.example/a.srt"}`))
		default:
			t.Errorf("unexpected call to %s", req.URL.Path)
		}
	}, map[string]string{conf.AssrtToken: " secret-token\n", conf.OpenSubtitlesAPIKey: "secret-key"})

	code, data, raw := subtitleReply(t, r, http.MethodGet, "/assrt/search?filelist=1&q=Dark+S01E03", "")
	if code != 200 || data["status"] != float64(401) || data["body"] != `{"status":20001}` {
		t.Errorf("assrt reply: %s", raw)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/open/download", strings.NewReader(`{"file_id":7}`))
	req.Header.Set("Authorization", "alist-login")
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `files.example`) || strings.Contains(w.Body.String(), "secret-key") {
		t.Errorf("download reply: %s", w.Body.String())
	}
}

func TestSubtitleCallWithoutAKeyStaysLocal(t *testing.T) {
	r := subtitleRouter(t, func(http.ResponseWriter, *http.Request) { t.Error("called the service without a key") }, nil)
	if code, _, _ := subtitleReply(t, r, http.MethodGet, "/assrt/search?q=x", ""); code != 404 {
		t.Errorf("code = %d", code)
	}
}

func TestSubtitleCallNeverTakesTheKeyToAnotherHost(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("followed a redirect to another host")
	}))
	defer other.Close()
	r := subtitleRouter(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.URL, http.StatusFound)
	}, map[string]string{conf.OpenSubtitlesAPIKey: "secret-key"})
	if code, _, _ := subtitleReply(t, r, http.MethodGet, "/open/search?query=x", ""); code != 502 {
		t.Errorf("code = %d", code)
	}
}

func TestAssrtCallsStayWithinTheQuotaAndLeaveOneForADownload(t *testing.T) {
	var calls atomic.Int32
	r := subtitleRouter(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":{}}}`))
	}, map[string]string{conf.AssrtToken: "t"})

	for i := 0; i < 20; i++ { // reopening the panel, changing languages
		if _, data, _ := subtitleReply(t, r, http.MethodGet, "/assrt/search?q=same", ""); data["status"] != float64(200) {
			t.Fatalf("repeat %d: %v", i, data)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("a repeated search made %d calls", calls.Load())
	}
	for _, q := range []string{"b", "c"} {
		subtitleReply(t, r, http.MethodGet, "/assrt/search?q="+q, "")
	}
	_, data, _ := subtitleReply(t, r, http.MethodGet, "/assrt/search?q=e", "")
	if wait, _ := data["retry_after"].(float64); data["status"] != float64(429) || wait < 1 || wait > 62 {
		t.Errorf("fourth search: %v", data)
	}
	if code, _, _ := subtitleReply(t, r, http.MethodGet, "/assrt/file?id=1", ""); code != 422 {
		t.Errorf("download after three searches: %d", code)
	}
	if _, data, _ = subtitleReply(t, r, http.MethodGet, "/assrt/file?id=2", ""); data["status"] != float64(429) {
		t.Errorf("fifth call: %v", data)
	}
	if calls.Load() != 4 {
		t.Errorf("Assrt got %d calls", calls.Load())
	}
}

func TestSubtitleQuotaNeverExceedsAnyWindow(t *testing.T) {
	q := &subtitleQuota{perMinute: 5, reserved: 1}
	now := time.Unix(0, 0)
	var sent []time.Time
	for i := 0; i < 600; i++ {
		if q.take(now, i%3 != 0) == 0 {
			sent = append(sent, now)
		}
		now = now.Add(time.Second)
	}
	for i := 5; i < len(sent); i++ {
		if gap := sent[i].Sub(sent[i-5]); gap <= time.Minute {
			t.Fatalf("six calls within %v", gap)
		}
	}
	if len(sent) < 45 {
		t.Errorf("only %d calls in ten minutes", len(sent))
	}
}

func TestAssrtRefusalForItsQuotaAsksToRetryAndIsNotKept(t *testing.T) {
	reply := `{"status":30900}`
	r := subtitleRouter(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(reply)) }, map[string]string{conf.AssrtToken: "t"})
	if _, data, _ := subtitleReply(t, r, http.MethodGet, "/assrt/search?q=a", ""); data["retry_after"] == nil {
		t.Errorf("reply: %v", data)
	}
	reply = `{"status":0}`
	if _, data, _ := subtitleReply(t, r, http.MethodGet, "/assrt/search?q=a", ""); data["body"] != reply {
		t.Errorf("retry: %v", data)
	}
}

// Assrt redirects its single-file link of a RAR upload to an error page.
func TestAssrtFileUnpacksTheUploadWhenTheFilesOwnLinkFails(t *testing.T) {
	var archive bytes.Buffer
	z := zip.NewWriter(&archive)
	for name, text := range map[string]string{"S01/Dark.S01E03.ass": "three", "S01/Dark.S01E04.ass": "four"} {
		f, _ := z.Create(name)
		_, _ = f.Write([]byte(text))
	}
	_ = z.Close()
	allowSubtitleHost = func(string) bool { return true }
	t.Cleanup(func() { allowSubtitleHost = isAssrtHost })
	var details atomic.Int32
	r := subtitleRouter(t, func(w http.ResponseWriter, req *http.Request) {
		base := "http://" + req.Host
		switch req.URL.Path {
		case "/assrt/sub/detail":
			details.Add(1)
			_, _ = w.Write([]byte(`{"status":0,"sub":{"subs":[{"filename":"Dark.zip","url":"` + base + `/archive","filelist":[{"f":"Dark.S01E03.ass","url":"` + base + `/single"},{"f":"gone.ass","url":"` + base + `/single"}]}]}}`))
		case "/single":
			http.Redirect(w, req, "/error", http.StatusFound)
		case "/archive":
			if req.Header.Get("Authorization") != "" {
				t.Error("the key went to the file host")
			}
			_, _ = w.Write(archive.Bytes())
		default:
			t.Errorf("unexpected call to %s", req.URL.Path)
		}
	}, map[string]string{conf.AssrtToken: "t"})
	for i := 0; i < 2; i++ {
		_, data, raw := subtitleReply(t, r, http.MethodGet, "/assrt/file?id=7&file=Dark.S01E03.ass", "")
		if data["name"] != "Dark.S01E03.ass" || data["file"] != base64.StdEncoding.EncodeToString([]byte("three")) {
			t.Fatalf("reply: %s", raw)
		}
	}
	if details.Load() != 1 {
		t.Errorf("a repeated download made %d calls", details.Load())
	}
	if code, _, _ := subtitleReply(t, r, http.MethodGet, "/assrt/file?id=7&file=gone.ass", ""); code != 422 {
		t.Errorf("a missing file returned %d, not an error", code)
	}
}

func TestAssrtFileLinksStayOnAssrt(t *testing.T) {
	for host, want := range map[string]bool{"file1.assrt.net": true, "assrt.net": true, "evilassrt.net": false, "127.0.0.1": false, "assrt.net.evil.com": false} {
		if isAssrtHost(host) != want {
			t.Errorf("isAssrtHost(%q) = %v", host, !want)
		}
	}
	for _, damaged := range []string{"Rar!\x1a\x07\x00junk", "PKjunk", "7z\xbc\xaf\x27\x1cjunk", ""} {
		if _, _, err := unpackSubtitle([]byte(damaged), "a.srt"); err == nil {
			t.Errorf("unpacked %q", damaged)
		}
	}
}
