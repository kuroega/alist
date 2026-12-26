package handles

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/setting"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	log "github.com/sirupsen/logrus"
)

const (
	subtitleRequestLimit  = 4 << 10
	subtitleResponseLimit = 8 << 20

	subtitleSearchTTL = time.Hour
)

// subtitleService is a subtitle search API whose key stays on the server.
type subtitleService struct {
	name       string
	baseURL    string
	settingKey string
	authorize  func(header http.Header, key string)
	quota      *subtitleQuota // nil when the service needs none
	// outcome reads a reply: whether it may be reused, and whether the
	// service refused it for its quota.
	outcome func(status int, body []byte) (reusable, limited bool)
}

var subtitleReplies subtitleReplyCache

// assrtOutcome reads the status Assrt puts in the body, whatever HTTP says.
func assrtOutcome(_ int, body []byte) (reusable, limited bool) {
	reply := struct {
		Status int `json:"status"`
	}{Status: -1}
	_ = json.Unmarshal(body, &reply)
	const found, notFound, overQuota = 0, 20900, 30900
	return reply.Status == found || reply.Status == notFound, reply.Status == overQuota
}

func (s subtitleService) key() string {
	return strings.TrimSpace(setting.GetStr(s.settingKey))
}

var subtitleServices = []subtitleService{
	{
		name: "opensubtitles", baseURL: "https://api.opensubtitles.com/api/v1", settingKey: conf.OpenSubtitlesAPIKey,
		authorize: func(header http.Header, key string) { header.Set("Api-Key", key) },
		outcome:   func(status int, _ []byte) (bool, bool) { return status == http.StatusOK, false },
	},
	{
		name: "assrt", baseURL: "https://api.assrt.net/v1", settingKey: conf.AssrtToken,
		authorize: func(header http.Header, key string) { header.Set("Authorization", "Bearer "+key) },
		// The token's quota is 5 calls a minute (GET /v1/user/quota), shared by
		// everyone using it or the same internet address. Assrt sometimes refuses
		// the fifth, so stay at 4. Fetching files doesn't count.
		quota:   &subtitleQuota{perMinute: 4, reserved: 1},
		outcome: assrtOutcome,
	},
}

var subtitleClient = &http.Client{
	// OpenSubtitles can take many seconds to answer on some networks.
	Timeout: 40 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		// Go forwards custom headers such as Api-Key to any host.
		if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
			return errors.New("redirected to another host")
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// SubtitleServices names the services that have a key, never the keys.
func SubtitleServices(c *gin.Context) {
	names := make([]string, 0, len(subtitleServices))
	for _, service := range subtitleServices {
		if service.key() != "" {
			names = append(names, service.name)
		}
	}
	common.SuccessResp(c, gin.H{"services": names})
}

func findSubtitleService(name string) (subtitleService, bool) {
	for _, service := range subtitleServices {
		if service.name == name {
			return service, true
		}
	}
	return subtitleService{}, false
}

// SubtitleCall forwards one API call with the server's key. The service's own
// status and body are returned inside the usual envelope, so a rejected key
// can't be mistaken for an expired AList login.
func SubtitleCall(name, path string) gin.HandlerFunc {
	return func(c *gin.Context) {
		service, ok := findSubtitleService(name)
		if !ok || service.key() == "" {
			common.ErrorStrResp(c, name+" has no key on this server", 404)
			return
		}
		target := path
		if c.Request.URL.RawQuery != "" {
			target += "?" + c.Request.URL.RawQuery
		}
		var body io.Reader
		if c.Request.Method == http.MethodPost {
			body = http.MaxBytesReader(c.Writer, c.Request.Body, subtitleRequestLimit)
		}
		isGet := c.Request.Method == http.MethodGet
		cacheKey := name + " " + target
		if isGet {
			if cached, ok := subtitleReplies.get(cacheKey, time.Now()); ok {
				common.SuccessResp(c, gin.H{"status": http.StatusOK, "body": cached})
				return
			}
		}
		result := service.call(c.Request.Context(), c.Request.Method, target, body, true)
		if isGet && result.reusable {
			subtitleReplies.put(cacheKey, string(result.data), time.Now(), subtitleSearchTTL)
		}
		result.send(c)
	}
}

// subtitleResult is a service's reply, an error, or how long to wait before
// a call its quota has no room for.
type subtitleResult struct {
	status   int
	data     []byte
	reusable bool
	wait     time.Duration
	err      error
}

func (r subtitleResult) send(c *gin.Context) {
	switch {
	case r.err != nil:
		common.ErrorStrResp(c, r.err.Error(), 502)
	case r.wait > 0:
		common.SuccessResp(c, gin.H{
			"status": http.StatusTooManyRequests, "body": "",
			"retry_after": int(math.Ceil(r.wait.Seconds())),
		})
	default:
		common.SuccessResp(c, gin.H{"status": r.status, "body": string(r.data)})
	}
}

func (s subtitleService) call(ctx context.Context, method, target string, body io.Reader, isSearch bool) subtitleResult {
	req, err := http.NewRequestWithContext(ctx, method, s.baseURL+target, body)
	if err != nil {
		return subtitleResult{err: errors.New("invalid subtitle request")}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Marquee v1.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	s.authorize(req.Header, s.key())
	if wait := s.quota.take(time.Now(), isSearch); wait > 0 {
		return subtitleResult{wait: wait}
	}
	resp, err := subtitleClient.Do(req)
	if err != nil {
		log.Warnf("subtitle service %s: %v", s.name, err)
		return subtitleResult{err: errors.New(s.name + " can't be reached")}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, subtitleResponseLimit+1))
	if err != nil || len(data) > subtitleResponseLimit {
		log.Warnf("subtitle service %s: unreadable reply (%d bytes): %v", s.name, len(data), err)
		return subtitleResult{err: errors.New(s.name + " sent an unreadable reply")}
	}
	reusable, limited := s.outcome(resp.StatusCode, data)
	if limited {
		// The key, or this network's address, is also in use somewhere this
		// server can't count.
		return subtitleResult{wait: 15 * time.Second}
	}
	return subtitleResult{status: resp.StatusCode, data: data, reusable: reusable}
}
