package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const filesPerPage = 100

// addedTypes counts native types a pull-request added, minus those it removed
type addedTypes struct {
	Property int `json:"property"`
	Return   int `json:"return"`
	Param    int `json:"param"`
	Closure  int `json:"closure"` // params and returns of closures and arrow functions
}

func (a addedTypes) plus(b addedTypes, sign int) addedTypes {
	return addedTypes{
		Property: a.Property + sign*b.Property,
		Return:   a.Return + sign*b.Return,
		Param:    a.Param + sign*b.Param,
		Closure:  a.Closure + sign*b.Closure,
	}
}

func (a addedTypes) sum() int {
	return a.Property + a.Return + a.Param + a.Closure
}

type changedFile struct {
	Filename string `json:"filename"`
	Patch    string `json:"patch"` // empty for binary and very large files
}

const modifierPattern = `(?:public|protected|private|static|readonly|final|abstract|var)(?:\(set\))?`

var (
	docLineRegex = regexp.MustCompile(`(?m)^[ \t]*\*.*$`)
	// strings stay on one line, so a hunk starting inside of one does not swallow the rest
	ignoredCodeRegex = regexp.MustCompile(`(?s:/\*.*?\*/)|//[^\n]*|#[^\[\n][^\n]*|'(?:\\.|[^'\\\n])*'|"(?:\\.|[^"\\\n])*"`)
	functionRegex    = regexp.MustCompile(`\b(?:function|fn)\b\s*&?\s*(\w*)\s*\(`)
	closureUseRegex  = regexp.MustCompile(`^\s*use\s*\([^)]*\)`)
	returnTypeRegex  = regexp.MustCompile(`^\s*:\s*[?(\\\w]`)
	attributeRegex   = regexp.MustCompile(`#\[[^\]]*\]`)
	modifiersRegex   = regexp.MustCompile(`^(?:` + modifierPattern + `\s+)+`)
	typedParamRegex  = regexp.MustCompile(`^[?(\\\w][\w\\|&()?\s]*?\s*&?\s*(?:\.\.\.)?\s*\$\w`)
	propertyRegex    = regexp.MustCompile(`(?m)^[ \t]*((?:` + modifierPattern + `[ \t]+)+[^\n$;={]*)\$\w`)
)

// countPatchTypes compares types before and after each hunk of a diff
func countPatchTypes(patch string) addedTypes {
	var total addedTypes
	var before, after strings.Builder
	flush := func() {
		total = total.plus(countTypes(after.String()), 1).plus(countTypes(before.String()), -1)
		before.Reset()
		after.Reset()
	}
	for _, line := range strings.Split(patch, "\n") {
		if line == "" {
			continue
		}
		code := line[1:] + "\n"
		switch line[0] {
		case '@':
			flush()
		case '+':
			after.WriteString(code)
		case '-':
			before.WriteString(code)
		case ' ':
			before.WriteString(code)
			after.WriteString(code)
		}
	}
	flush()
	return total
}

// countTypes counts native types in a piece of PHP code
func countTypes(code string) addedTypes {
	types, _ := countTypePositions(code)
	return types
}

// countTypePositions counts native types, and all the places that could have one
func countTypePositions(code string) (types, possible addedTypes) {
	// whole comments first, the lines left are from a docblock cut by the start of the hunk
	code = docLineRegex.ReplaceAllString(ignoredCodeRegex.ReplaceAllString(code, "''"), "")

	var rest strings.Builder // code without signatures, where properties are left
	for {
		match := functionRegex.FindStringSubmatchIndex(code)
		if match == nil {
			break
		}
		rest.WriteString(code[:match[0]])
		// "$fn(", "->fn(" and "::fn(" are calls
		isCall := match[0] > 0 && strings.ContainsRune("$>:", rune(code[match[0]-1]))
		name := code[match[2]:match[3]]
		isClosure := name == ""
		params, tail := splitParams(code[match[1]:])
		if isCall {
			code = code[match[1]:]
			continue
		}
		code = tail

		for _, param := range params {
			param = strings.TrimSpace(attributeRegex.ReplaceAllString(param, ""))
			if !strings.Contains(param, "$") { // no params or trailing comma
				continue
			}
			modifiers := modifiersRegex.FindString(param)
			one := addedTypes{Param: 1}
			switch {
			case modifiers != "": // promoted property
				one = addedTypes{Property: 1}
			case isClosure:
				one = addedTypes{Closure: 1}
			}
			possible = possible.plus(one, 1)
			if typedParamRegex.MatchString(param[len(modifiers):]) {
				types = types.plus(one, 1)
			}
		}

		if isClosure {
			code = code[len(closureUseRegex.FindString(code)):]
		}
		one := addedTypes{Return: 1}
		if isClosure {
			one = addedTypes{Closure: 1}
		}
		if returnTypeRegex.MatchString(code) {
			types = types.plus(one, 1)
			possible = possible.plus(one, 1)
		} else if name != "__construct" && name != "__destruct" { // these cannot have one
			possible = possible.plus(one, 1)
		}
	}
	rest.WriteString(code)

	for _, match := range propertyRegex.FindAllStringSubmatch(rest.String(), -1) {
		declaration := strings.TrimSpace(match[1]) + " "
		if modifiersRegex.FindString(declaration) != declaration {
			types.Property++
			possible.Property++
		} else if declaration != "static " { // static variable in a function
			possible.Property++
		}
	}
	return types, possible
}

// splitParams splits code after the opening bracket to params and the code behind the closing one
func splitParams(code string) ([]string, string) {
	var params []string
	depth, start := 0, 0
	for i, char := range code {
		switch char {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth == 0 {
				return append(params, code[start:i]), code[i+1:]
			}
			depth--
		case ',':
			if depth == 0 {
				params = append(params, code[start:i])
				start = i + 1
			}
		}
	}
	// signature cut by the end of the hunk
	return append(params, code[start:]), ""
}

// fillAddedTypes counts types of merged pull-requests in parallel; known ones are reused, as merged diffs never change.
// A failed one is left empty, so the next export tries it again.
func fillAddedTypes(ctx context.Context, token string, pullRequests []exportedPullRequest, known map[string]*addedTypes) {
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range pullRequests {
		pr := &pullRequests[i]
		if pr.State != "merged" {
			continue
		}
		if types := known[pr.URL]; types != nil {
			pr.AddedTypes = types
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			types, err := fetchAddedTypes(ctx, token, pr.Repository, pr.Number)
			if err != nil {
				fmt.Fprintf(os.Stderr, "types of %s skipped: %s\n", pr.URL, err)
				return
			}
			pr.AddedTypes = &types
		}()
	}
	wg.Wait()
}

// previousProjects reads the previous export
func previousProjects(output string) ([]projectExport, error) {
	paths, err := filepath.Glob(filepath.Join(output, "projects", "*.json"))
	if err != nil {
		return nil, err
	}
	var projects []projectExport
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var project projectExport
		if err := json.Unmarshal(data, &project); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		projects = append(projects, project)
	}
	return projects, nil
}

// knownAddedTypes takes counts from the previous export, by pull-request url
func knownAddedTypes(previous []projectExport) map[string]*addedTypes {
	known := map[string]*addedTypes{}
	for _, project := range previous {
		for _, pr := range project.PullRequests {
			if pr.AddedTypes != nil {
				known[pr.URL] = pr.AddedTypes
			}
		}
	}
	return known
}

func fetchAddedTypes(ctx context.Context, token, repo string, number int) (addedTypes, error) {
	var total addedTypes
	for page := 1; ; page++ {
		files, err := fetchChangedFiles(ctx, token, repo, number, page)
		if err != nil {
			return addedTypes{}, err
		}
		for _, file := range files {
			if strings.HasSuffix(file.Filename, ".php") {
				total = total.plus(countPatchTypes(file.Patch), 1)
			}
		}
		// GitHub lists at most 3000 files
		if len(files) < filesPerPage || page == 30 {
			break
		}
	}
	return addedTypes{
		Property: max(0, total.Property),
		Return:   max(0, total.Return),
		Param:    max(0, total.Param),
		Closure:  max(0, total.Closure),
	}, nil
}

func fetchChangedFiles(ctx context.Context, token, repo string, number, page int) ([]changedFile, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	url := fmt.Sprintf("https://api.github.com/repos/%s/pulls/%d/files?per_page=%d&page=%d", repo, number, filesPerPage, page)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New(res.Status)
	}
	var files []changedFile
	err = json.NewDecoder(res.Body).Decode(&files)
	return files, err
}
