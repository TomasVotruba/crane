package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const storeSchema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS projects (position INTEGER PRIMARY KEY, repo TEXT NOT NULL, data TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS pull_requests (
	repo TEXT NOT NULL,
	position INTEGER NOT NULL,
	url TEXT NOT NULL,
	number INTEGER NOT NULL,
	title TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	created_at TEXT NOT NULL,
	merged_at TEXT,
	draft INTEGER NOT NULL,
	ci TEXT NOT NULL,
	conflict INTEGER NOT NULL,
	actions TEXT NOT NULL,
	action_key TEXT NOT NULL,
	failed_checks TEXT NOT NULL,
	ignored_checks TEXT NOT NULL,
	PRIMARY KEY (repo, position)
);
CREATE TABLE IF NOT EXISTS agent_runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	repo TEXT NOT NULL,
	rule TEXT NOT NULL,
	status TEXT NOT NULL,
	started_at TEXT NOT NULL,
	finished_at TEXT,
	link TEXT NOT NULL DEFAULT '',
	log TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS checked (url TEXT NOT NULL, actions TEXT NOT NULL, checked_at TEXT NOT NULL, PRIMARY KEY (url, actions));
CREATE TABLE IF NOT EXISTS favorites (repo TEXT PRIMARY KEY);
`

// store keeps the dashboard, the checked "Needs action" items, the favorite projects and the agent runs in SQLite
type store struct {
	db *sql.DB
}

func openStore(path string) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(storeSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	// columns added after the table was made; they are there already on every start but the first one
	for _, column := range []string{"agent_runs ADD COLUMN title", "agent_runs ADD COLUMN body", "pull_requests ADD COLUMN branch"} {
		if _, err := db.Exec("ALTER TABLE " + column + " TEXT NOT NULL DEFAULT ''"); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			db.Close()
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	return &store{db: db}, nil
}

func (s *store) Close() error {
	return s.db.Close()
}

// actionKey is the same for the same actions in any order
func actionKey(actions []string) string {
	sorted := slices.Clone(actions)
	slices.Sort(sorted)
	return strings.Join(sorted, ",")
}

// saveDashboard replaces the stored data and forgets checked items that need no action anymore
func (s *store) saveDashboard(d dashboard) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"meta", "projects", "pull_requests"} {
		if _, err := tx.Exec("DELETE FROM " + table); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("INSERT INTO meta (key, value) VALUES ('updated_at', ?), ('since', ?)", d.UpdatedAt.Format(time.RFC3339Nano), d.Since); err != nil {
		return err
	}
	for i, project := range d.Projects {
		pullRequests := project.PullRequests
		project.PullRequests = nil
		data, err := json.Marshal(project)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO projects (position, repo, data) VALUES (?, ?, ?)", i, project.Repo, data); err != nil {
			return err
		}
		for j, pr := range pullRequests {
			actions, _ := json.Marshal(pr.Actions)
			failed, _ := json.Marshal(pr.FailedChecks)
			ignored, _ := json.Marshal(pr.IgnoredChecks)
			if _, err := tx.Exec(`INSERT INTO pull_requests (repo, position, url, number, title, branch, state, created_at, merged_at, draft, ci, conflict, actions, action_key, failed_checks, ignored_checks)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				project.Repo, j, pr.URL, pr.Number, pr.Title, pr.Branch, pr.State, pr.CreatedAt, pr.MergedAt, pr.Draft, pr.CI, pr.Conflict, actions, actionKey(pr.Actions), failed, ignored); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`DELETE FROM checked WHERE NOT EXISTS (
		SELECT 1 FROM pull_requests p WHERE p.url = checked.url AND p.action_key = checked.actions AND p.action_key != '')`); err != nil {
		return err
	}
	return tx.Commit()
}

// loadDashboard returns an empty dashboard when nothing is stored yet
func (s *store) loadDashboard() (dashboard, error) {
	var d dashboard
	var updatedAt string
	err := s.db.QueryRow("SELECT value FROM meta WHERE key = 'updated_at'").Scan(&updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return dashboard{}, nil
	}
	if err != nil {
		return dashboard{}, err
	}
	if d.UpdatedAt, err = time.Parse(time.RFC3339Nano, updatedAt); err != nil {
		return dashboard{}, err
	}
	if err := s.db.QueryRow("SELECT value FROM meta WHERE key = 'since'").Scan(&d.Since); err != nil {
		return dashboard{}, err
	}

	rows, err := s.db.Query("SELECT data FROM projects ORDER BY position")
	if err != nil {
		return dashboard{}, err
	}
	defer rows.Close()
	index := map[string]int{}
	for rows.Next() {
		var data []byte
		var project dashboardProject
		if err := rows.Scan(&data); err != nil {
			return dashboard{}, err
		}
		if err := json.Unmarshal(data, &project); err != nil {
			return dashboard{}, err
		}
		project.PullRequests = []dashboardPullRequest{}
		index[project.Repo] = len(d.Projects)
		d.Projects = append(d.Projects, project)
	}
	if err := rows.Err(); err != nil {
		return dashboard{}, err
	}

	prs, err := s.db.Query(`SELECT repo, url, number, title, branch, state, created_at, merged_at, draft, ci, conflict, actions, failed_checks, ignored_checks
		FROM pull_requests ORDER BY repo, position`)
	if err != nil {
		return dashboard{}, err
	}
	defer prs.Close()
	for prs.Next() {
		var repo string
		var pr dashboardPullRequest
		var actions, failed, ignored []byte
		if err := prs.Scan(&repo, &pr.URL, &pr.Number, &pr.Title, &pr.Branch, &pr.State, &pr.CreatedAt, &pr.MergedAt, &pr.Draft, &pr.CI, &pr.Conflict, &actions, &failed, &ignored); err != nil {
			return dashboard{}, err
		}
		for _, field := range []struct {
			data []byte
			out  *[]string
		}{{actions, &pr.Actions}, {failed, &pr.FailedChecks}, {ignored, &pr.IgnoredChecks}} {
			if err := json.Unmarshal(field.data, field.out); err != nil {
				return dashboard{}, err
			}
		}
		if i, ok := index[repo]; ok {
			d.Projects[i].PullRequests = append(d.Projects[i].PullRequests, pr)
		}
	}
	return d, prs.Err()
}

// check hides a "Needs action" item on the homepage until its actions change
func (s *store) check(url string, actions []string) error {
	_, err := s.db.Exec("INSERT OR IGNORE INTO checked (url, actions, checked_at) VALUES (?, ?, ?)", url, actionKey(actions), time.Now().UTC().Format(time.RFC3339))
	return err
}

// checked are keys of checked items, the url and the action key joined by a space, the same as in the page
func (s *store) checked() ([]string, error) {
	rows, err := s.db.Query("SELECT url || ' ' || actions FROM checked ORDER BY url, actions")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []string{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// setFavorite adds or removes the star of a project
func (s *store) setFavorite(repo string, favorite bool) error {
	query := "DELETE FROM favorites WHERE repo = ?"
	if favorite {
		query = "INSERT OR IGNORE INTO favorites (repo) VALUES (?)"
	}
	_, err := s.db.Exec(query, repo)
	return err
}

func (s *store) favorites() (map[string]bool, error) {
	rows, err := s.db.Query("SELECT repo FROM favorites")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repos := map[string]bool{}
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, err
		}
		repos[repo] = true
	}
	return repos, rows.Err()
}

func (s *store) addAgentRun(run agentRun) (int64, error) {
	result, err := s.db.Exec("INSERT INTO agent_runs (repo, rule, status, started_at, log) VALUES (?, ?, ?, ?, ?)",
		run.Repo, run.Rule, run.Status, run.StartedAt.Format(time.RFC3339), run.Log)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *store) finishAgentRun(run agentRun, finishedAt time.Time) error {
	_, err := s.db.Exec("UPDATE agent_runs SET status = ?, link = ?, title = ?, body = ?, finished_at = ? WHERE id = ?",
		run.Status, run.Link, run.Title, run.Body, finishedAt.Format(time.RFC3339), run.ID)
	return err
}

// failRunningRuns closes the runs a stopped server left behind
func (s *store) failRunningRuns(finishedAt time.Time) error {
	_, err := s.db.Exec("UPDATE agent_runs SET status = 'failed', finished_at = ? WHERE status = 'running'", finishedAt.Format(time.RFC3339))
	return err
}

// agentRuns are all runs, the oldest first
func (s *store) agentRuns() ([]agentRun, error) {
	rows, err := s.db.Query("SELECT id, repo, rule, status, started_at, finished_at, link, title, body, log FROM agent_runs ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := []agentRun{}
	for rows.Next() {
		var run agentRun
		var startedAt string
		var finishedAt *string
		if err := rows.Scan(&run.ID, &run.Repo, &run.Rule, &run.Status, &startedAt, &finishedAt, &run.Link, &run.Title, &run.Body, &run.Log); err != nil {
			return nil, err
		}
		if run.StartedAt, err = time.Parse(time.RFC3339, startedAt); err != nil {
			return nil, err
		}
		if finishedAt != nil {
			finished, err := time.Parse(time.RFC3339, *finishedAt)
			if err != nil {
				return nil, err
			}
			run.FinishedAt = &finished
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}
