package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const monthlyTTL = 24 * time.Hour // the numbers move slowly

// splitPackages are the main packages of projects published on Packagist only in parts, or under another name
var splitPackages = map[string]string{
	"codeigniter4/CodeIgniter4": "codeigniter4/framework",
	"lunarphp/lunar":            "lunarphp/core",
	"mautic/mautic":             "mautic/core-lib",
}

// exportRepository publishes "crane export" to its "data" branch
const exportRepository = "TomasVotruba/crane"

// monthlyNumbers are from the last 30 days; downloads are null for projects that are not on Packagist
type monthlyNumbers struct {
	MergedPRs int    `json:"merged_prs"`
	Package   string `json:"package"`
	Downloads *int   `json:"downloads"`
	// both from the export, only for projects with a merged pull-request
	PHPStan      *usedTool            `json:"phpstan"`
	Dependencies *projectDependencies `json:"dependencies"`
	// median time of GitHub Actions on a pull-request commit, from job times, null without them
	CIMinutes *float64 `json:"ci_minutes"`
}

type monthlyCache struct {
	UpdatedAt time.Time                 `json:"updated_at"`
	Projects  map[string]monthlyNumbers `json:"projects"`
}

// loadMonthly reads the numbers from the cache file, or again once it is old or misses a project.
// On a failure it returns the cached numbers together with the error.
func loadMonthly(ctx context.Context, token, path string, repos []string, now time.Time) (map[string]monthlyNumbers, error) {
	var cache monthlyCache
	if err := readJSON(path, &cache); err != nil {
		cache = monthlyCache{} // missing or broken, read again
	}
	isMissing := func(repo string) bool {
		_, found := cache.Projects[repo]
		return !found
	}
	if now.Sub(cache.UpdatedAt) < monthlyTTL && !slices.ContainsFunc(repos, isMissing) {
		return cache.Projects, nil
	}
	fetched, err := fetchMonthly(ctx, token, repos, now)
	if err != nil {
		return cache.Projects, err
	}
	return fetched, writeJSON(path, monthlyCache{UpdatedAt: now, Projects: fetched})
}

func fetchMonthly(ctx context.Context, token string, repos []string, now time.Time) (map[string]monthlyNumbers, error) {
	candidates := make([]candidate, len(repos))
	for i, repo := range repos {
		candidates[i].Repo = repo
	}
	var names map[string]string
	var exported map[string]projectExport
	var mergedErr, namesErr, exportedErr error
	var wg sync.WaitGroup
	wg.Go(func() { exported, exportedErr = fetchExported(ctx, token, repos) })
	wg.Go(func() {
		mergedErr = countMergedPullRequests(ctx, token, candidates, now.AddDate(0, 0, -30).Format(time.DateOnly))
	})
	wg.Go(func() { names, namesErr = fetchPackageNames(ctx, token, repos) })
	wg.Wait()
	if err := errors.Join(mergedErr, namesErr, exportedErr); err != nil {
		return nil, err
	}

	numbers := make([]monthlyNumbers, len(repos))
	errs := make([]error, len(repos))
	ciErrs := make([]error, len(repos))
	sem := make(chan struct{}, parallel)
	for i, c := range candidates {
		numbers[i].MergedPRs = c.Merged
		numbers[i].Dependencies = exported[c.Repo].Dependencies
		if tools := exported[c.Repo].Tools; tools != nil {
			numbers[i].PHPStan = tools.PHPStan
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var err error
			if numbers[i].CIMinutes, err = fetchCIMinutes(ctx, token, c.Repo); err != nil {
				ciErrs[i] = err
			}
		})
		name := names[c.Repo]
		if name == "" {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			numbers[i].Downloads, errs[i] = fetchDownloads(ctx, name, c.Repo)
			if numbers[i].Downloads != nil {
				numbers[i].Package = name
			}
		})
	}
	wg.Wait()

	byRepo := map[string]monthlyNumbers{}
	for i, repo := range repos {
		byRepo[repo] = numbers[i]
	}
	// CI minutes are optional, a failure does not drop the other numbers
	logMonthlyError(errors.Join(ciErrs...))
	return byRepo, errors.Join(errs...)
}

// fetchExported reads the export file of each project, left out when there is none
func fetchExported(ctx context.Context, token string, repos []string) (map[string]projectExport, error) {
	owner, name, _ := strings.Cut(exportRepository, "/")
	batches := slices.Collect(slices.Chunk(repos, batchSize))
	errs := make([]error, len(batches))
	found := make([]map[string]projectExport, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var query strings.Builder
			fmt.Fprintf(&query, "query { repository(owner: %q, name: %q) {", owner, name)
			for j, repo := range batch {
				fmt.Fprintf(&query, ` f%d: object(expression: %q) { ... on Blob { text } }`, j, "data:projects/"+projectFilename(repo))
			}
			query.WriteString(" } }")

			var out struct {
				Repository map[string]*struct {
					Text string `json:"text"`
				} `json:"repository"`
			}
			if errs[i] = graphql(ctx, token, query.String(), nil, &out); errs[i] != nil {
				return
			}
			found[i] = map[string]projectExport{}
			for j, repo := range batch {
				var project projectExport
				if blob := out.Repository[fmt.Sprintf("f%d", j)]; blob != nil && json.Unmarshal([]byte(blob.Text), &project) == nil {
					found[i][repo] = project
				}
			}
		})
	}
	wg.Wait()

	byRepo := map[string]projectExport{}
	for _, batch := range found {
		maps.Copy(byRepo, batch)
	}
	return byRepo, errors.Join(errs...)
}

// fetchPackageNames reads names from root composer.json files, left out when there is none
func fetchPackageNames(ctx context.Context, token string, repos []string) (map[string]string, error) {
	batches := slices.Collect(slices.Chunk(repos, batchSize))
	results := make([][]string, len(batches))
	errs := make([]error, len(batches))
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i, batch := range batches {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var query strings.Builder
			query.WriteString("query {")
			for j, repo := range batch {
				owner, name, _ := strings.Cut(repo, "/")
				fmt.Fprintf(&query, ` r%d: repository(owner: %q, name: %q) { object(expression: "HEAD:composer.json") { ... on Blob { text } } }`, j, owner, name)
			}
			query.WriteString(" }")

			var out map[string]struct {
				Object struct {
					Text string `json:"text"`
				} `json:"object"`
			}
			errs[i] = graphql(ctx, token, query.String(), nil, &out)
			for j := range batch {
				results[i] = append(results[i], packageName(out[fmt.Sprintf("r%d", j)].Object.Text))
			}
		})
	}
	wg.Wait()

	names := map[string]string{}
	for i, name := range slices.Concat(results...) {
		names[repos[i]] = name
		if split, found := splitPackages[repos[i]]; found {
			names[repos[i]] = split
		}
	}
	return names, errors.Join(errs...)
}

// packageName is empty without a valid composer.json or a name in it
func packageName(composerJSON string) string {
	var composer struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal([]byte(composerJSON), &composer)
	if strings.Count(composer.Name, "/") != 1 {
		return ""
	}
	return strings.ToLower(composer.Name)
}

// fetchDownloads returns nil when the package is not on Packagist or belongs to someone else
func fetchDownloads(ctx context.Context, name, repo string) (*int, error) {
	found, err := fetchPackage(ctx, name)
	if err != nil || found == nil {
		return nil, err
	}
	if !sameOwner(found.Repository, repo) {
		return nil, nil
	}
	return &found.Downloads.Monthly, nil
}

// sameOwner is false for a project that kept the package name of its starter kit, e.g. "laravel/react-starter-kit"
func sameOwner(repositoryURL, repo string) bool {
	owner, _, _ := strings.Cut(repo, "/")
	return strings.HasPrefix(strings.ToLower(repositoryURL), strings.ToLower("https://github.com/"+owner+"/"))
}

// addMonthly replaces the older count from projects.json and adds downloads
func addMonthly(projects []listedProject, monthly map[string]monthlyNumbers) {
	for i, p := range projects {
		if numbers, found := monthly[p.Repo]; found {
			projects[i].MergedPRs30d = numbers.MergedPRs
			projects[i].Package = numbers.Package
			projects[i].Downloads30d = numbers.Downloads
			projects[i].PHPStan = numbers.PHPStan
			projects[i].Dependencies = numbers.Dependencies
			projects[i].CIMinutes = numbers.CIMinutes
		}
	}
}

// logMonthlyError keeps the page working without the monthly numbers
func logMonthlyError(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "monthly numbers:", err)
	}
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
