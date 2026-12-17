package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	issueRepo      = "TomasVotruba/crane"
	issueAuthor    = "TomasVotruba" // only own issues are updated, as anyone can open one in a public repository
	titleSeparator = " - "
	createPause    = 2 * time.Second  // GitHub limits how fast new issues can be created
	listDelay      = 30 * time.Second // new issues show up in the GitHub list with a delay
)

type issue struct {
	Number      int             `json:"number"`
	Title       string          `json:"title"`
	Body        string          `json:"body"`
	PullRequest json.RawMessage `json:"pull_request"`
}

// repo reads the repository from a title like "craftcms/cms - 30/33", empty for other issues
func (i issue) repo() string {
	repo, _, found := strings.Cut(i.Title, titleSeparator)
	if !found || !strings.Contains(repo, "/") || strings.Contains(repo, " ") {
		return ""
	}
	return repo
}

// projectIssues makes one issue per repository, sorted by name, closed pull-requests left out
func projectIssues(all []pullRequest) []issue {
	byRepo := map[string][]pullRequest{}
	for _, pr := range all {
		if pr.State != "CLOSED" {
			byRepo[pr.Repository.NameWithOwner] = append(byRepo[pr.Repository.NameWithOwner], pr)
		}
	}

	issues := make([]issue, 0, len(byRepo))
	for repo, prs := range byRepo {
		merged := 0
		for _, pr := range prs {
			if pr.State == "MERGED" {
				merged++
			}
		}
		issues = append(issues, issue{
			Title: fmt.Sprintf("%s%s%d/%d", repo, titleSeparator, merged, len(prs)),
			Body:  issueBody(prs, merged == len(prs)),
		})
	}
	sort.Slice(issues, func(a, b int) bool {
		return strings.ToLower(issues[a].Title) < strings.ToLower(issues[b].Title)
	})
	return issues
}

// issueBody lists pull-requests of one repository, open first, merged ones checked
func issueBody(prs []pullRequest, allMerged bool) string {
	sort.SliceStable(prs, func(a, b int) bool {
		return prs[a].State == "OPEN" && prs[b].State != "OPEN"
	})

	var b strings.Builder
	fmt.Fprintf(&b, "Merged and open pull-requests since %s, plus open ones from the last 3 weeks. Updated with `go run ./cmd/my-prs -issues`.\n\n", since)
	if allMerged {
		b.WriteString("⚠️ All merged, needs more PRs\n\n")
	}
	for _, pr := range prs {
		check := " "
		if pr.State == "MERGED" {
			check = "x"
		}
		warning := ""
		if pr.needsRebase() {
			warning = " 🔴 **needs rebase**"
		}
		fmt.Fprintf(&b, "- [%s] %s %s%s\n", check, pr.CreatedAt[:10], pr.URL, warning)
	}
	return b.String()
}

// syncIssues creates missing issues and updates those with a changed title or body
func (c client) syncIssues(wanted []issue) error {
	// parallel runs, e.g. crontab and a hook, would create the same issue twice
	lock, err := os.OpenFile(filepath.Join(os.TempDir(), "crane-my-prs.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	existing, err := c.existingIssues()
	if err != nil {
		return err
	}
	created := false
	defer func() {
		// keep the lock until the next run can see the new issues
		if created {
			time.Sleep(listDelay)
		}
	}()
	for _, want := range wanted {
		current, found := existing[want.repo()]
		if !found {
			if err := c.saveIssue(http.MethodPost, "", want); err != nil {
				return err
			}
			created = true
			fmt.Printf("Created %s\n", want.Title)
			time.Sleep(createPause)
			continue
		}
		if current.Title == want.Title && strings.TrimSpace(current.Body) == strings.TrimSpace(want.Body) {
			continue
		}
		if err := c.saveIssue(http.MethodPatch, fmt.Sprintf("/%d", current.Number), want); err != nil {
			return err
		}
		fmt.Printf("Updated #%d %s\n", current.Number, want.Title)
	}
	return nil
}

// existingIssues returns open and closed project issues by repository
func (c client) existingIssues() (map[string]issue, error) {
	existing := map[string]issue{}
	for page := 1; ; page++ {
		data, err := c.rest(http.MethodGet, fmt.Sprintf("?state=all&creator=%s&per_page=100&page=%d", issueAuthor, page), nil)
		if err != nil {
			return nil, err
		}
		var issues []issue
		if err := json.Unmarshal(data, &issues); err != nil {
			return nil, err
		}
		for _, i := range issues {
			// newest first, so the oldest issue wins
			if i.PullRequest == nil && i.repo() != "" {
				existing[i.repo()] = i
			}
		}
		if len(issues) < 100 {
			return existing, nil
		}
	}
}

func (c client) saveIssue(method, path string, i issue) error {
	payload, err := json.Marshal(map[string]string{"title": i.Title, "body": i.Body})
	if err != nil {
		return err
	}
	_, err = c.rest(method, path, payload)
	return err
}

// rest calls the issues endpoint of the crane repository
func (c client) rest(method, path string, payload []byte) ([]byte, error) {
	req, err := http.NewRequest(method, "https://api.github.com/repos/"+issueRepo+"/issues"+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s issues%s: github responded %s: %s", method, path, resp.Status, data)
	}
	return data, nil
}
