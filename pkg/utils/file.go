package utils

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

type GitHubContent struct {
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

var (
	remoteConfigMu     sync.RWMutex
	remoteConfigByFile = make(map[string]remoteConfigTarget)
)

// remoteConfigTarget is the GitHub location of a config file: repo as "owner/name", path as the
// file path inside that repo.
type remoteConfigTarget struct {
	repo string
	path string
}

// ConfigureRemoteConfigForFile sets where filename is read from. There are no defaults: if repo or
// path is empty, ReadFile fails for filename.
func ConfigureRemoteConfigForFile(filename string, repo string, path string) {
	remoteConfigMu.Lock()
	defer remoteConfigMu.Unlock()
	remoteConfigByFile[filename] = remoteConfigTarget{
		repo: normalizeGitHubRepo(repo),
		path: strings.Trim(strings.TrimSpace(path), "/"),
	}
}

func getRemoteConfigForFile(filename string) (remoteConfigTarget, error) {
	remoteConfigMu.RLock()
	defer remoteConfigMu.RUnlock()

	target, ok := remoteConfigByFile[filename]
	if !ok {
		return target, fmt.Errorf("no remote location configured for %s", filename)
	}
	if target.repo == "" || target.path == "" {
		return target, fmt.Errorf("remote location for %s is incomplete: repository %q, path %q", filename, target.repo, target.path)
	}
	return target, nil
}

func normalizeGitHubRepo(repo string) string {
	repo = strings.TrimSpace(repo)
	repo = strings.TrimPrefix(repo, "https://")
	repo = strings.TrimPrefix(repo, "http://")
	repo = strings.TrimPrefix(repo, "www.")
	repo = strings.TrimPrefix(repo, "github.com/")
	repo = strings.Trim(repo, "/")
	return repo
}

func readFromRemote(target remoteConfigTarget, branch string) (data []byte, err error) {
	URL := "https://api.github.com/repos/" + target.repo + "/contents/" + target.path
	if branch != "" {
		URL += "?ref=" + url.QueryEscape(branch)
	}

	req, err := http.NewRequest("GET", URL, nil)
	if err != nil {
		return nil, err
	}

	//Optional authentication
	githubToken := Getenv("GITHUB_TOKEN", "")
	if githubToken != "" {
		log.Info("Set github token for API requests")
		req.Header.Set("Authorization", "token "+githubToken)
	}

	time.Sleep(350 * time.Millisecond)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	rateLimitRemaining, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining"))
	if err != nil {
		log.Error("rateLimitRemaining for github API calls: ", err)
	}
	log.Info("remaining github API calls: ", rateLimitRemaining)

	//Only applies for anonymous calls or exhausted PAT limits
	if rateLimitRemaining == 0 {
		rateLimitReset, errParseInt := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64)
		if errParseInt != nil {
			log.Error("rateLimitReset for github API calls: ", errParseInt)
		}

		timeWait := rateLimitReset - time.Now().Unix()
		if timeWait < 0 {
			timeWait = 0
		}

		log.Warnf("Rate limit reached, waiting for refresh in %v", time.Duration(timeWait)*time.Second)
		time.Sleep(time.Duration(timeWait+30) * time.Second)

		resp.Body.Close()
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode != 200 {
		body, _ := io.ReadAll(resp.Body)
		err = fmt.Errorf("GitHub API error: %s\n%s", resp.Status, string(body))
		return nil, err
	}

	var gh GitHubContent
	if err = json.NewDecoder(resp.Body).Decode(&gh); err != nil {
		return nil, err
	}
	data, err = base64.StdEncoding.DecodeString(gh.Content)
	return

}

// ReadFile reads filename from the GitHub location set by ConfigureRemoteConfigForFile, at branch
// (empty: the repository's default branch). There is no local fallback.
func ReadFile(filename string, branch string) ([]byte, error) {
	target, err := getRemoteConfigForFile(filename)
	if err != nil {
		return nil, err
	}
	data, err := readFromRemote(target, branch)
	if err != nil {
		return nil, fmt.Errorf("read %s from %s/%s (ref %q): %w", filename, target.repo, target.path, branch, err)
	}
	log.Infof("Read %s from %s/%s (ref %q)", filename, target.repo, target.path, branch)
	return data, nil
}
