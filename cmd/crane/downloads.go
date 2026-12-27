package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	popularPages       = 2  // of the most popular Packagist packages, 100 on each
	downloadsLimit     = 10 // packages are listed
	downloadsMinMerged = 20 // merged pull-requests in the last 30 days, leaves out read-only splits too
)

// skippedOwners do not want our pull-requests in any of their packages, see "Selection rules" in CLAUDE.md
var skippedOwners = []string{"symfony", "guzzle", "sebastianbergmann"}

// skippedPackages have only generated code or data, or are PHP extensions written in C
var skippedPackages = []string{"googleapis/google-api-php-client-services", "php-amqp/php-amqp", "mongodb/mongo-php-driver", "FriendsOfPHP/security-advisories"}

var githubRepoRegex = regexp.MustCompile(`(?i)^(?:https?://|git@|git://)github\.com[/:]([\w.-]+/[\w.-]+?)(?:\.git)?/?$`)

// downloadedPackage is a much downloaded one without any pull-request of mine
type downloadedPackage struct {
	Repo         string `json:"repo"`
	Package      string `json:"package"`
	Downloads30d int    `json:"downloads_30d"`
	Stars        int    `json:"stars"`
	MergedPRs30d int    `json:"merged_prs_30d"`
	Listed       bool   `json:"listed"` // in projects.json

	mine int // my pull-requests of all time
}

type downloadsCache struct {
	UpdatedAt time.Time           `json:"updated_at"`
	Packages  []downloadedPackage `json:"packages"`
}

// loadDownloads reads the packages from the cache file, or again once it is old.
// On a failure it returns the cached ones together with the error.
func loadDownloads(ctx context.Context, token, path string, projects []listedProject, now time.Time) ([]downloadedPackage, error) {
	var cache downloadsCache
	if err := readJSON(path, &cache); err != nil {
		cache = downloadsCache{} // missing or broken, read again
	}
	if now.Sub(cache.UpdatedAt) < monthlyTTL {
		return cache.Packages, nil
	}
	fetched, err := fetchDownloadedPackages(ctx, token, projects, now)
	if err != nil {
		return cache.Packages, err
	}
	return fetched, writeJSON(path, downloadsCache{UpdatedAt: now, Packages: fetched})
}

func fetchDownloadedPackages(ctx context.Context, token string, projects []listedProject, now time.Time) ([]downloadedPackage, error) {
	popular, err := fetchPopularPackages(ctx)
	if err != nil {
		return nil, err
	}
	packages := downloadCandidates(popular, projects)
	if err := fillRepositories(ctx, token, packages, now.AddDate(0, 0, -30).Format(time.DateOnly)); err != nil {
		return nil, err
	}
	return mostDownloaded(packages), nil
}

// fetchPopularPackages reads the most popular packages from Packagist, with their repository and downloads
func fetchPopularPackages(ctx context.Context) ([]downloadedPackage, error) {
	var names []string
	for page := 1; page <= popularPages; page++ {
		var out struct {
			Packages []struct {
				Name string `json:"name"`
			} `json:"packages"`
		}
		if _, err := fetchPackagist(ctx, fmt.Sprintf("explore/popular.json?per_page=100&page=%d", page), &out); err != nil {
			return nil, err
		}
		for _, item := range out.Packages {
			names = append(names, item.Name)
		}
	}

	packages := make([]downloadedPackage, len(names))
	errs := make([]error, len(names))
	sem := make(chan struct{}, 2*parallel)
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			found, err := fetchPackage(ctx, name)
			if err != nil || found == nil {
				errs[i] = err
				return
			}
			if match := githubRepoRegex.FindStringSubmatch(found.Repository); match != nil {
				packages[i] = downloadedPackage{Repo: match[1], Package: name, Downloads30d: found.Downloads.Monthly}
			}
		})
	}
	wg.Wait()
	return packages, errors.Join(errs...)
}

type packagistPackage struct {
	Repository string `json:"repository"`
	Downloads  struct {
		Monthly int `json:"monthly"`
	} `json:"downloads"`
}

// fetchPackage returns nil when the package is not on Packagist
func fetchPackage(ctx context.Context, name string) (*packagistPackage, error) {
	var out struct {
		Package packagistPackage `json:"package"`
	}
	found, err := fetchPackagist(ctx, "packages/"+name+".json", &out)
	if err != nil || !found {
		return nil, err
	}
	return &out.Package, nil
}

// fetchPackagist decodes a JSON page into out, false when there is no such page
func fetchPackagist(ctx context.Context, path string, out any) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://packagist.org/"+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "crane")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%s: packagist responded %s", path, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}

// downloadCandidates joins popular packages with the listed projects, one per repository with its most downloaded
// package, without those that do not want our pull-requests
func downloadCandidates(popular []downloadedPackage, projects []listedProject) []downloadedPackage {
	skip := map[string]bool{}
	for _, repo := range slices.Concat(excludedRepos, skippedPackages) {
		skip[strings.ToLower(repo)] = true
	}
	listed := map[string]bool{}
	all := slices.Clone(popular)
	for _, project := range projects {
		repo := strings.ToLower(project.Repo)
		listed[repo] = true
		if project.Avoid != nil {
			skip[repo] = true
		}
		if project.Downloads30d != nil {
			all = append(all, downloadedPackage{Repo: project.Repo, Package: project.Package, Downloads30d: *project.Downloads30d})
		}
	}
	sort.SliceStable(all, func(a, b int) bool { return all[a].Downloads30d > all[b].Downloads30d })

	var candidates []downloadedPackage
	for _, item := range all {
		repo := strings.ToLower(item.Repo)
		owner, _, _ := strings.Cut(repo, "/")
		if repo == "" || skip[repo] || slices.Contains(skippedOwners, owner) {
			continue
		}
		skip[repo] = true
		item.Listed = listed[repo]
		candidates = append(candidates, item)
	}
	return candidates
}

// fillRepositories adds stars, merged pull-requests since the date and the count of mine, in parallel batches
func fillRepositories(ctx context.Context, token string, packages []downloadedPackage, since string) error {
	batches := slices.Collect(slices.Chunk(packages, batchSize))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var query strings.Builder
			query.WriteString("query {")
			for j, item := range batch {
				owner, name, _ := strings.Cut(item.Repo, "/")
				fmt.Fprintf(&query, " r%d: repository(owner: %q, name: %q) { stargazerCount }", j, owner, name)
				fmt.Fprintf(&query, " m%d: search(type: ISSUE, query: %q, first: 0) { issueCount }", j, fmt.Sprintf("repo:%s is:pr is:merged merged:>=%s", item.Repo, since))
				fmt.Fprintf(&query, " a%d: search(type: ISSUE, query: %q, first: 0) { issueCount }", j, fmt.Sprintf("repo:%s is:pr author:%s", item.Repo, exportAuthor))
			}
			query.WriteString(" }")

			var out map[string]struct {
				Stars int `json:"stargazerCount"`
				Count int `json:"issueCount"`
			}
			if errs[i] = graphql(ctx, token, query.String(), nil, &out); errs[i] != nil {
				return
			}
			for j := range batch {
				batch[j].Stars = out[fmt.Sprintf("r%d", j)].Stars
				batch[j].MergedPRs30d = out[fmt.Sprintf("m%d", j)].Count
				batch[j].mine = out[fmt.Sprintf("a%d", j)].Count
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// mostDownloaded keeps the first downloadsLimit active packages without any pull-request of mine
func mostDownloaded(packages []downloadedPackage) []downloadedPackage {
	found := []downloadedPackage{}
	for _, item := range packages {
		if item.mine == 0 && item.MergedPRs30d >= downloadsMinMerged && len(found) < downloadsLimit {
			found = append(found, item)
		}
	}
	return found
}
