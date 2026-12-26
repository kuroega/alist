package handles

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/server/common"
	"github.com/bodgit/sevenzip"
	"github.com/gin-gonic/gin"
	"github.com/nwaples/rardecode/v2"
	log "github.com/sirupsen/logrus"
	"golang.org/x/text/encoding/simplifiedchinese"
)

const (
	subtitleFileLimit    = 8 << 20
	subtitleArchiveLimit = 32 << 20
	subtitleArchiveFiles = 5000
)

var errNoSubtitleFile = errors.New("no readable subtitle file")

type assrtFile struct {
	Name string `json:"f"`
	URL  string `json:"url"`
}

type assrtDetail struct {
	Status int `json:"status"`
	Sub    struct {
		Subs json.RawMessage `json:"subs"`
	} `json:"sub"`
}

type assrtSub struct {
	Filename string      `json:"filename"`
	URL      string      `json:"url"`
	Files    []assrtFile `json:"filelist"`
}

// subtitleFileClient fetches files without a key. Assrt answers a link it
// can't serve with a redirect to an error page, so redirects aren't followed.
var subtitleFileClient = &http.Client{
	Timeout:       40 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// AssrtFile returns one subtitle file of an upload. Assrt's links are signed
// and expire, so they are used at once and never kept; the file itself is.
func AssrtFile(c *gin.Context) {
	id, err := strconv.Atoi(c.Query("id"))
	if err != nil || id <= 0 {
		common.ErrorStrResp(c, "invalid subtitle id", 400)
		return
	}
	wanted := c.Query("file")
	cacheKey := fmt.Sprintf("assrt-file %d %s", id, wanted)
	if cached, ok := subtitleReplies.get(cacheKey, time.Now()); ok {
		name, data, _ := strings.Cut(cached, "\n")
		sendSubtitleFile(c, name, []byte(data))
		return
	}
	service, ok := findSubtitleService("assrt")
	if !ok || service.key() == "" {
		common.ErrorStrResp(c, "assrt has no key on this server", 404)
		return
	}
	result := service.call(c.Request.Context(), http.MethodGet, "/sub/detail?id="+strconv.Itoa(id), nil, false)
	if result.err != nil || result.wait > 0 {
		result.send(c)
		return
	}
	var detail assrtDetail
	if err := json.Unmarshal(result.data, &detail); err != nil || detail.Status != 0 {
		result.send(c) // the client reads the service's own error
		return
	}
	var subs []assrtSub // Assrt sends {} instead of [] when there are none
	if err := json.Unmarshal(detail.Sub.Subs, &subs); err != nil || len(subs) == 0 {
		common.ErrorStrResp(c, errNoSubtitleFile.Error(), 422)
		return
	}
	name, data, err := fetchAssrtFile(c.Request.Context(), subs[0], wanted)
	if err != nil {
		log.Warnf("assrt subtitle %d: %v", id, err)
		if errors.Is(err, errNoSubtitleFile) {
			common.ErrorStrResp(c, errNoSubtitleFile.Error(), 422)
		} else {
			common.ErrorStrResp(c, "assrt's file can't be downloaded", 502)
		}
		return
	}
	subtitleReplies.put(cacheKey, name+"\n"+string(data), time.Now(), subtitleSearchTTL)
	sendSubtitleFile(c, name, data)
}

// sendSubtitleFile keeps the bytes as they are; subtitles come in many
// encodings and JSON strings would mangle them. []byte becomes base64.
func sendSubtitleFile(c *gin.Context, name string, data []byte) {
	common.SuccessResp(c, gin.H{"status": http.StatusOK, "body": "", "name": name, "file": data})
}

// fetchAssrtFile uses the link to the single file, and unpacks the whole
// upload when that fails: Assrt's own unpacking doesn't work for RAR uploads.
func fetchAssrtFile(ctx context.Context, sub assrtSub, wanted string) (string, []byte, error) {
	var direct error
	for _, file := range sub.Files {
		if (wanted == "" && isTextSubtitle(file.Name)) || (wanted != "" && file.Name == wanted) {
			data, err := getAssrtFile(ctx, file.URL, subtitleFileLimit)
			if err == nil {
				return baseName(file.Name), data, nil
			}
			direct = err
			wanted = file.Name
			break
		}
	}
	if isTextSubtitle(sub.Filename) {
		if wanted != "" && baseName(wanted) != baseName(sub.Filename) {
			return "", nil, errNoSubtitleFile
		}
		data, err := getAssrtFile(ctx, sub.URL, subtitleFileLimit)
		return baseName(sub.Filename), data, err
	}
	archive, err := getAssrtFile(ctx, sub.URL, subtitleArchiveLimit)
	if err != nil {
		return "", nil, errors.Join(direct, err)
	}
	return unpackSubtitle(archive, wanted)
}

func isAssrtHost(host string) bool {
	return host == "assrt.net" || strings.HasSuffix(host, ".assrt.net") ||
		host == "makedie.me" || strings.HasSuffix(host, ".makedie.me")
}

var allowSubtitleHost = isAssrtHost

func getAssrtFile(ctx context.Context, link string, limit int64) ([]byte, error) {
	target, err := url.Parse(link)
	if err != nil || !allowSubtitleHost(target.Hostname()) {
		return nil, errors.New("unexpected file link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Marquee v1.0")
	resp, err := subtitleFileClient.Do(req)
	if err != nil {
		// The error text would carry the signed link.
		var failed *url.Error
		if errors.As(err, &failed) {
			err = failed.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("file link answered %d", resp.StatusCode)
	}
	return readLimited(resp.Body, limit)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || int64(len(data)) > limit {
		return nil, errNoSubtitleFile
	}
	return data, nil
}

func isTextSubtitle(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".srt", ".ass", ".ssa":
		return true
	}
	return false
}

// archiveName reads names Windows tools stored in the Chinese code page.
func archiveName(name string) string {
	if !utf8.ValidString(name) {
		if decoded, err := simplifiedchinese.GB18030.NewDecoder().String(name); err == nil {
			name = decoded
		}
	}
	return strings.ReplaceAll(name, `\`, "/")
}

func baseName(name string) string { return path.Base(strings.ReplaceAll(name, `\`, "/")) }

// unpackSubtitle finds a file by its path, else by a name only one file has.
// It never settles for a different one: that could be another episode.
func unpackSubtitle(archive []byte, wanted string) (string, []byte, error) {
	var names []string
	if err := walkArchive(archive, func(name string, _ func() ([]byte, error)) (bool, error) {
		if isTextSubtitle(name) {
			names = append(names, name)
		}
		return false, nil
	}); err != nil {
		return "", nil, err
	}
	match := matchSubtitle(names, wanted)
	if match == "" {
		return "", nil, errNoSubtitleFile
	}
	var data []byte
	err := walkArchive(archive, func(name string, read func() ([]byte, error)) (bool, error) {
		if name != match {
			return false, nil
		}
		var err error
		data, err = read()
		return true, err
	})
	return baseName(match), data, err
}

func matchSubtitle(names []string, wanted string) string {
	if wanted == "" || len(names) == 1 {
		if len(names) == 0 {
			return ""
		}
		return names[0]
	}
	wanted = strings.ReplaceAll(wanted, `\`, "/")
	var sameBase []string
	for _, name := range names {
		if name == wanted {
			return name
		}
		if strings.EqualFold(baseName(name), baseName(wanted)) {
			sameBase = append(sameBase, name)
		}
	}
	if len(sameBase) == 1 {
		return sameBase[0]
	}
	return ""
}

type archiveVisitor func(name string, read func() ([]byte, error)) (stop bool, err error)

func walkArchive(archive []byte, visit archiveVisitor) (err error) {
	// The archive is untrusted; a decoder's panic must not outlive this call.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("damaged archive: %v", r)
		}
	}()
	opened := func(open func() (io.ReadCloser, error)) func() ([]byte, error) {
		return func() ([]byte, error) {
			r, err := open()
			if err != nil {
				return nil, err
			}
			defer r.Close()
			return readLimited(r, subtitleFileLimit)
		}
	}
	size := int64(len(archive))
	switch {
	case bytes.HasPrefix(archive, []byte("Rar!")):
		r, err := rardecode.NewReader(bytes.NewReader(archive))
		if err != nil {
			return err
		}
		for i := 0; i < subtitleArchiveFiles; i++ {
			header, err := r.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if header.IsDir {
				continue
			}
			stop, err := visit(archiveName(header.Name), func() ([]byte, error) { return readLimited(r, subtitleFileLimit) })
			if stop || err != nil {
				return err
			}
		}
	case bytes.HasPrefix(archive, []byte("PK")):
		r, err := zip.NewReader(bytes.NewReader(archive), size)
		if err != nil {
			return err
		}
		for _, file := range r.File {
			if stop, err := visit(archiveName(file.Name), opened(file.Open)); stop || err != nil {
				return err
			}
		}
	case bytes.HasPrefix(archive, []byte("7z\xbc\xaf\x27\x1c")):
		r, err := sevenzip.NewReader(bytes.NewReader(archive), size)
		if err != nil {
			return err
		}
		for _, file := range r.File {
			if stop, err := visit(archiveName(file.Name), opened(file.Open)); stop || err != nil {
				return err
			}
		}
	default:
		return errNoSubtitleFile
	}
	return nil
}
