// badumsh: back up pg_dumpall dumps for one or more containers over
// SSH, keep the last N dumps per container, and browse/diff them from a
// simple text-menu TUI.
//
// Single file, standard library only (no external modules to fetch), so it
// builds anywhere with just `go build`.
//
// Usage:
//
//	badumsh -init                 # write an example config.yml here
//	badumsh                       # interactive menu (uses ./config.yml)
//	badumsh -config path.yml       # use a specific config file
//	badumsh -backup               # run the backups + retention, then exit
//	badumsh -summary               # print latest-vs-previous report, exit
//	badumsh -cleanup               # preview retention cleanup, exit
//	badumsh -cleanup -yes          # actually delete old dumps, exit
//	badumsh -validate               # parse+validate config only, exit
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------

type ContainerConfig struct {
	Name string
	User string
}

type Config struct {
	Destination  string
	SSHHost      string
	Retention    int
	Containers   []ContainerConfig
	NtfyTopic    string
	NtfyServer   string
	HeartbeatURL string
}

func defaultConfig() *Config {
	return &Config{Retention: 3}
}

func leadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else if r == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func stripComment(s string) string {
	inQuote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			inQuote = c
			continue
		}
		if c == '#' {
			return s[:i]
		}
	}
	return s
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func splitKV(s string) (string, string) {
	idx := strings.Index(s, ":")
	if idx < 0 {
		return strings.TrimSpace(s), ""
	}
	key := strings.TrimSpace(s[:idx])
	val := unquote(s[idx+1:])
	return key, val
}

// parseConfig is a hand-rolled parser for the small YAML subset we need:
// top-level "key: value" scalars, plus one "containers:" list of
// "- name: x" / "user: y" entries. This avoids depending on any external
// YAML library.
func parseConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := defaultConfig()
	lines := strings.Split(string(data), "\n")

	i := 0
	for i < len(lines) {
		raw := lines[i]
		line := stripComment(raw)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			i++
			continue
		}
		indent := leadingSpaces(line)
		if indent != 0 {
			// Stray indentation at top level; ignore defensively.
			i++
			continue
		}

		key, val := splitKV(trimmed)

		if key == "containers" {
			i++
			for i < len(lines) {
				raw2 := lines[i]
				line2 := stripComment(raw2)
				trimmed2 := strings.TrimSpace(line2)
				if trimmed2 == "" {
					i++
					continue
				}
				indent2 := leadingSpaces(line2)
				if indent2 == 0 {
					break // back to top level
				}
				if !strings.HasPrefix(trimmed2, "- ") {
					// Not a new list item at this level; skip defensively.
					i++
					continue
				}
				cur := ContainerConfig{}
				rest := strings.TrimSpace(trimmed2[2:])
				if rest != "" {
					k, v := splitKV(rest)
					applyContainerField(&cur, k, v)
				}
				i++
				for i < len(lines) {
					raw3 := lines[i]
					line3 := stripComment(raw3)
					trimmed3 := strings.TrimSpace(line3)
					if trimmed3 == "" {
						i++
						continue
					}
					indent3 := leadingSpaces(line3)
					if indent3 <= indent2 {
						break
					}
					k, v := splitKV(trimmed3)
					applyContainerField(&cur, k, v)
					i++
				}
				if cur.Name != "" {
					cfg.Containers = append(cfg.Containers, cur)
				}
			}
			continue
		}

		switch key {
		case "destination":
			cfg.Destination = val
		case "ssh_host":
			cfg.SSHHost = val
		case "retention":
			if n, err := strconv.Atoi(val); err == nil && n > 0 {
				cfg.Retention = n
			}
		case "ntfy_topic":
			cfg.NtfyTopic = val
		case "ntfy_server":
			cfg.NtfyServer = val
		case "heartbeat_url":
			cfg.HeartbeatURL = val
		}
		i++
	}

	return cfg, nil
}

func applyContainerField(c *ContainerConfig, key, val string) {
	switch key {
	case "name":
		c.Name = val
	case "user":
		c.User = val
	}
}

func (c *Config) validate() error {
	var problems []string
	if c.Destination == "" {
		problems = append(problems, "destination is not set")
	}
	if c.SSHHost == "" {
		problems = append(problems, "ssh_host is not set")
	}
	if len(c.Containers) == 0 {
		problems = append(problems, "no containers configured")
	}
	for _, ct := range c.Containers {
		if ct.User == "" {
			problems = append(problems, fmt.Sprintf("container %q has no user set", ct.Name))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid config:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

const exampleConfig = `# badumsh configuration
# Where dumps are stored on this machine.
destination: 

# SSH destination (must already work passwordless, e.g. via ssh-agent/keys),
# same as "ssh $ssh_host ..." on the command line.
ssh_host: mike@arnold

# How many of the most recent dumps to keep per container. Older ones are
# deleted after each backup run (or via -cleanup).
retention: 3

# Each container is dumped with: ssh $ssh_host "docker exec <name> pg_dumpall -U <user>"
# containers:
#   - name: example
#     user: postgres

# --- optional: notifications for unattended/cron runs ---
#
# ntfy.sh topic to notify on backup failure or detected irregularities
# (missing table/db/role, row-count drop, suspiciously small dump, etc).
# Pick any hard-to-guess topic name - anyone who knows it can read your
# notifications, since public ntfy topics aren't access-controlled.
# Subscribe on your phone/desktop at https://ntfy.sh/<topic>
# ntfy_topic: database-backups-a8f3c1

# Only needed if you're self-hosting ntfy; defaults to https://ntfy.sh
# ntfy_server: https://ntfy.sh

# Optional "dead man's switch": pinged after every backup run that
# completes without a hard failure (regardless of whether irregularities
# were flagged - that's what ntfy_topic is for). If this ping stops
# arriving, a service like healthchecks.io (free) alerts you that the
# *job itself* has stopped running - e.g. the cron entry got removed, the
# server rebooted and cron didn't come back, disk is full, etc. This is
# the failure mode ntfy_topic above can't catch, since it depends on the
# backup process running at all.
# heartbeat_url: https://hc-ping.com/your-uuid-here
`

func writeExampleConfig(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists, not overwriting", path)
	}
	return os.WriteFile(path, []byte(exampleConfig), 0644)
}

// ---------------------------------------------------------------------
// Dump parsing
// ---------------------------------------------------------------------

type DatabaseStats struct {
	Tables map[string]int // table -> row count
}

func newDatabaseStats() *DatabaseStats {
	return &DatabaseStats{Tables: map[string]int{}}
}

func (d *DatabaseStats) totalRows() int {
	sum := 0
	for _, n := range d.Tables {
		sum += n
	}
	return sum
}

type DumpStats struct {
	Path      string
	DumpDate  time.Time
	Container string
	Size      int64
	LineCount int
	Databases map[string]*DatabaseStats
	DBOrder   []string // insertion order, for stable display
	Roles     []string
	Warnings  []string
}

func (d *DumpStats) totalRows() int {
	sum := 0
	for _, db := range d.Databases {
		sum += db.totalRows()
	}
	return sum
}

func (d *DumpStats) totalTables() int {
	sum := 0
	for _, db := range d.Databases {
		sum += len(db.Tables)
	}
	return sum
}

func (d *DumpStats) looksHealthy() bool {
	return len(d.Warnings) == 0
}

const minSaneSize = 200
const minSaneLines = 10

var (
	filenameRe    = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})-(.+)-dump\.sql$`)
	connectRe     = regexp.MustCompile(`^\\connect\s+"?([A-Za-z0-9_.\-]+)"?`)
	roleRe        = regexp.MustCompile(`^CREATE ROLE\s+"?([A-Za-z0-9_.\-]+)"?`)
	copyStartRe   = regexp.MustCompile(`^COPY\s+([^\s(]+)`)
	createTableRe = regexp.MustCompile(`^CREATE TABLE\s+(?:IF NOT EXISTS\s+)?"?([A-Za-z0-9_."\-]+)"?`)
)

func parseDump(path string) (*DumpStats, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}

	base := filepath.Base(path)
	var dumpDate time.Time
	var container string
	if m := filenameRe.FindStringSubmatch(base); m != nil {
		dumpDate, _ = time.Parse("2006-01-02", m[1])
		container = m[2]
	} else {
		dumpDate = info.ModTime()
		container = strings.TrimSuffix(base, filepath.Ext(base))
	}

	stats := &DumpStats{
		Path:      path,
		DumpDate:  dumpDate,
		Container: container,
		Size:      info.Size(),
		Databases: map[string]*DatabaseStats{},
	}

	currentDB := "(globals)"
	stats.Databases[currentDB] = newDatabaseStats()
	stats.DBOrder = append(stats.DBOrder, currentDB)

	f, err := os.Open(path)
	if err != nil {
		stats.Warnings = append(stats.Warnings, fmt.Sprintf("Failed to read file: %v", err))
		return stats, nil
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)

	inCopy := false
	copyTable := ""
	copyRows := 0
	lineCount := 0

	for {
		lineBytes, err := reader.ReadString('\n')
		if len(lineBytes) > 0 {
			lineCount++
			line := strings.TrimRight(lineBytes, "\r\n")

			if inCopy {
				if line == "\\." {
					stats.Databases[currentDB].Tables[copyTable] += copyRows
					inCopy = false
					copyRows = 0
				} else {
					copyRows++
				}
			} else if strings.HasPrefix(line, "\\connect") {
				if m := connectRe.FindStringSubmatch(line); m != nil {
					currentDB = m[1]
					if _, ok := stats.Databases[currentDB]; !ok {
						stats.Databases[currentDB] = newDatabaseStats()
						stats.DBOrder = append(stats.DBOrder, currentDB)
					}
				}
			} else if strings.HasPrefix(line, "CREATE ROLE") {
				if m := roleRe.FindStringSubmatch(line); m != nil {
					stats.Roles = append(stats.Roles, m[1])
				}
			} else if strings.HasPrefix(line, "CREATE TABLE") {
				if m := createTableRe.FindStringSubmatch(line); m != nil {
					if _, ok := stats.Databases[currentDB].Tables[m[1]]; !ok {
						stats.Databases[currentDB].Tables[m[1]] = 0
					}
				}
			} else if strings.HasPrefix(line, "COPY ") {
				if strings.HasSuffix(strings.TrimRight(line, " "), "FROM stdin;") {
					if m := copyStartRe.FindStringSubmatch(line); m != nil {
						inCopy = true
						copyTable = m[1]
						copyRows = 0
					}
				}
			}
		}
		if err != nil {
			break // EOF or read error; either way, stop
		}
	}

	stats.LineCount = lineCount

	if stats.Size < minSaneSize || lineCount < minSaneLines {
		stats.Warnings = append(stats.Warnings, fmt.Sprintf(
			"Dump is suspiciously small (%d bytes, %d lines) - the backup may have failed silently.",
			stats.Size, lineCount,
		))
	}
	if len(stats.Roles) == 0 && stats.totalTables() == 0 {
		stats.Warnings = append(stats.Warnings, "No roles or tables found at all - dump may be empty or malformed.")
	}

	return stats, nil
}

// scanBackupDir returns dumps grouped by container, each list sorted oldest -> newest.
func scanBackupDir(dir string) (map[string][]*DumpStats, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byContainer := map[string][]*DumpStats{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "-dump.sql") {
			continue
		}
		stats, err := parseDump(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		byContainer[stats.Container] = append(byContainer[stats.Container], stats)
	}
	for c := range byContainer {
		sort.Slice(byContainer[c], func(i, j int) bool {
			return byContainer[c][i].DumpDate.Before(byContainer[c][j].DumpDate)
		})
	}
	return byContainer, nil
}

// ---------------------------------------------------------------------
// Diffing
// ---------------------------------------------------------------------

type RowChange struct {
	Table    string
	PrevRows int
	CurrRows int
	HasPct   bool
	Pct      float64
}

type DBDetail struct {
	NewTables     []string
	MissingTables []string
	RowChanges    []RowChange
}

type DumpDiff struct {
	Prev             *DumpStats
	Curr             *DumpStats
	SizeDelta        int64
	HasSizePct       bool
	SizePct          float64
	NewDatabases     []string
	MissingDatabases []string
	NewRoles         []string
	MissingRoles     []string
	DBDetails        map[string]DBDetail
	Warnings         []string
}

func (d *DumpDiff) hasIrregularities() bool {
	return len(d.Warnings) > 0
}

const rowDropWarnPct = 20.0
const sizeDropWarnPct = 10.0

func stringSetDiff(a, b map[string]bool) (onlyA, onlyB []string) {
	for k := range a {
		if !b[k] {
			onlyA = append(onlyA, k)
		}
	}
	for k := range b {
		if !a[k] {
			onlyB = append(onlyB, k)
		}
	}
	sort.Strings(onlyA)
	sort.Strings(onlyB)
	return
}

func toSet(items []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range items {
		m[s] = true
	}
	return m
}

func diffDumps(prev, curr *DumpStats) *DumpDiff {
	diff := &DumpDiff{Prev: prev, Curr: curr, DBDetails: map[string]DBDetail{}}

	diff.SizeDelta = curr.Size - prev.Size
	if prev.Size != 0 {
		diff.HasSizePct = true
		diff.SizePct = float64(diff.SizeDelta) / float64(prev.Size) * 100
	}

	prevDBs := map[string]bool{}
	for k := range prev.Databases {
		prevDBs[k] = true
	}
	currDBs := map[string]bool{}
	for k := range curr.Databases {
		currDBs[k] = true
	}
	missingDBs, newDBs := stringSetDiff(prevDBs, currDBs)
	diff.NewDatabases = newDBs
	diff.MissingDatabases = missingDBs

	prevRoles := toSet(prev.Roles)
	currRoles := toSet(curr.Roles)
	missingRoles, newRoles := stringSetDiff(prevRoles, currRoles)
	diff.NewRoles = newRoles
	diff.MissingRoles = missingRoles

	for _, w := range curr.Warnings {
		diff.Warnings = append(diff.Warnings, fmt.Sprintf("[%s] %s", curr.DumpDate.Format("2006-01-02"), w))
	}

	if diff.HasSizePct && diff.SizePct <= -sizeDropWarnPct {
		diff.Warnings = append(diff.Warnings, fmt.Sprintf(
			"Dump size shrank by %.1f%% (%d -> %d bytes)", -diff.SizePct, prev.Size, curr.Size))
	}
	for _, db := range missingDBs {
		diff.Warnings = append(diff.Warnings, fmt.Sprintf("Database '%s' present in previous dump but missing now", db))
	}
	for _, role := range missingRoles {
		diff.Warnings = append(diff.Warnings, fmt.Sprintf("Role '%s' present in previous dump but missing now", role))
	}

	var commonDBs []string
	for k := range prevDBs {
		if currDBs[k] {
			commonDBs = append(commonDBs, k)
		}
	}
	sort.Strings(commonDBs)

	for _, db := range commonDBs {
		prevTables := prev.Databases[db].Tables
		currTables := curr.Databases[db].Tables

		prevTableSet := map[string]bool{}
		for t := range prevTables {
			prevTableSet[t] = true
		}
		currTableSet := map[string]bool{}
		for t := range currTables {
			currTableSet[t] = true
		}
		missingTables, newTables := stringSetDiff(prevTableSet, currTableSet)

		var commonTables []string
		for t := range prevTableSet {
			if currTableSet[t] {
				commonTables = append(commonTables, t)
			}
		}
		sort.Strings(commonTables)

		var changes []RowChange
		for _, t := range commonTables {
			pRows := prevTables[t]
			cRows := currTables[t]
			rc := RowChange{Table: t, PrevRows: pRows, CurrRows: cRows}
			if pRows != 0 {
				rc.HasPct = true
				rc.Pct = float64(cRows-pRows) / float64(pRows) * 100
			}
			changes = append(changes, rc)

			if rc.HasPct && rc.Pct <= -rowDropWarnPct {
				diff.Warnings = append(diff.Warnings, fmt.Sprintf(
					"[%s] table '%s' row count dropped %.1f%% (%d -> %d)", db, t, -rc.Pct, pRows, cRows))
			} else if pRows > 0 && cRows == 0 {
				diff.Warnings = append(diff.Warnings, fmt.Sprintf(
					"[%s] table '%s' went from %d rows to 0", db, t, pRows))
			}
		}
		for _, t := range missingTables {
			diff.Warnings = append(diff.Warnings, fmt.Sprintf("[%s] table '%s' is missing in the latest dump", db, t))
		}

		diff.DBDetails[db] = DBDetail{NewTables: newTables, MissingTables: missingTables, RowChanges: changes}
	}

	return diff
}

// ---------------------------------------------------------------------
// Retention: keep the last N dumps per container, delete the rest.
// ---------------------------------------------------------------------

type CleanupPlan struct {
	Keep   []*DumpStats
	Remove []*DumpStats
}

func (p *CleanupPlan) bytesReclaimed() int64 {
	var n int64
	for _, d := range p.Remove {
		n += d.Size
	}
	return n
}

// planCleanup assumes dumps is sorted oldest -> newest (as scanBackupDir returns).
func planCleanup(dumps []*DumpStats, keepCount int) *CleanupPlan {
	if keepCount < 1 {
		keepCount = 1
	}
	if len(dumps) <= keepCount {
		return &CleanupPlan{Keep: dumps}
	}
	cut := len(dumps) - keepCount
	return &CleanupPlan{
		Keep:   dumps[cut:],
		Remove: dumps[:cut],
	}
}

func applyCleanup(plan *CleanupPlan) []error {
	var errs []error
	for _, d := range plan.Remove {
		if err := os.Remove(d.Path); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Path, err))
		}
	}
	return errs
}

// ---------------------------------------------------------------------
// Backup execution
// ---------------------------------------------------------------------

// runBackups performs a backup of every configured container and applies
// retention. It returns a list of human-readable issues encountered along
// the way (hard failures and detected irregularities) - an empty slice
// means everything looked clean. Callers (cron/systemd) use this to decide
// whether to notify and what exit code to return.
func runBackups(cfg *Config, out io.Writer) ([]string, error) {
	if err := os.MkdirAll(cfg.Destination, 0755); err != nil {
		return nil, fmt.Errorf("creating destination dir: %w", err)
	}

	// Snapshot what existed before this run so we can diff each new dump
	// against the previous one for the same container.
	before, err := scanBackupDir(cfg.Destination)
	if err != nil {
		before = map[string][]*DumpStats{}
	}

	var issues []string
	dateStr := time.Now().Format("2006-01-02")

	for _, c := range cfg.Containers {
		filename := fmt.Sprintf("%s-%s-dump.sql", dateStr, c.Name)
		path := filepath.Join(cfg.Destination, filename)

		fmt.Fprintf(out, "Backing up %s (user=%s) -> %s\n", c.Name, c.User, filename)

		tmpPath := path + ".tmp"
		f, err := os.Create(tmpPath)
		if err != nil {
			msg := fmt.Sprintf("%s: could not create output file: %v", c.Name, err)
			fmt.Fprintf(out, "  FAILED to create output file: %v\n", err)
			issues = append(issues, msg)
			continue
		}

		remoteCmd := fmt.Sprintf("docker exec %s pg_dumpall -U %s", c.Name, c.User)
		cmd := exec.Command("ssh",
			"-o", "BatchMode=yes", // never wait on a passphrase/host-key prompt in a headless/cron context
			"-o", "ConnectTimeout=10",
			cfg.SSHHost, remoteCmd)
		cmd.Stdout = f
		var stderr strings.Builder
		cmd.Stderr = &stderr

		err = cmd.Run()
		// Rename only a complete dump, so a failed run keeps the one from earlier today.
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(tmpPath, path)
		}

		if err != nil {
			os.Remove(tmpPath)
			fmt.Fprintf(out, "  FAILED: %v\n", err)
			msg := fmt.Sprintf("%s: backup command failed: %v", c.Name, err)
			if stderr.Len() > 0 {
				stderrMsg := strings.TrimSpace(stderr.String())
				fmt.Fprintf(out, "  stderr: %s\n", stderrMsg)
				msg += fmt.Sprintf(" (stderr: %s)", stderrMsg)
			}
			issues = append(issues, msg)
			continue
		}

		info, statErr := os.Stat(path)
		if statErr == nil {
			fmt.Fprintf(out, "  OK (%s)\n", humanSize(info.Size()))
		}

		// Check the freshly-written dump for irregularities: parse warnings
		// on their own (e.g. suspiciously small file) if there's no previous
		// dump to diff against, or a full diff against the previous dump.
		if newStats, perr := parseDump(path); perr == nil {
			prevList := before[c.Name]
			if len(prevList) > 0 {
				diff := diffDumps(prevList[len(prevList)-1], newStats)
				for _, w := range diff.Warnings {
					issues = append(issues, fmt.Sprintf("%s: %s", c.Name, w))
				}
			} else {
				for _, w := range newStats.Warnings {
					issues = append(issues, fmt.Sprintf("%s: %s", c.Name, w))
				}
			}
		}

		// Retention: keep only the most recent N dumps for this container.
		dumps, err := scanBackupDir(cfg.Destination)
		if err != nil {
			continue
		}
		plan := planCleanup(dumps[c.Name], cfg.Retention)
		if len(plan.Remove) > 0 {
			errs := applyCleanup(plan)
			fmt.Fprintf(out, "  Retention: removed %d old dump(s) (%s)\n",
				len(plan.Remove)-len(errs), humanSize(plan.bytesReclaimed()))
			for _, e := range errs {
				fmt.Fprintf(out, "    failed to remove: %v\n", e)
				issues = append(issues, fmt.Sprintf("%s: retention cleanup failed: %v", c.Name, e))
			}
		}
	}

	return issues, nil
}

// ---------------------------------------------------------------------
// Notifications (ntfy.sh push + optional dead-man's-switch heartbeat)
// ---------------------------------------------------------------------

func notifyNtfy(cfg *Config, title, message, priority string) {
	if cfg.NtfyTopic == "" {
		return
	}
	server := strings.TrimRight(cfg.NtfyServer, "/")
	if server == "" {
		server = "https://ntfy.sh"
	}
	url := server + "/" + cfg.NtfyTopic

	req, err := http.NewRequest("POST", url, strings.NewReader(message))
	if err != nil {
		fmt.Fprintf(os.Stderr, "ntfy: could not build request: %v\n", err)
		return
	}
	if title != "" {
		req.Header.Set("Title", title)
	}
	if priority != "" {
		req.Header.Set("Priority", priority)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ntfy: send failed: %v\n", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		fmt.Fprintf(os.Stderr, "ntfy: unexpected status %d\n", resp.StatusCode)
	}
}

func pingHeartbeat(cfg *Config) {
	if cfg.HeartbeatURL == "" {
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(cfg.HeartbeatURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "heartbeat: ping failed: %v\n", err)
		return
	}
	resp.Body.Close()
}

// ---------------------------------------------------------------------
// Rendering helpers
// ---------------------------------------------------------------------

func humanSize(n int64) string {
	size := float64(n)
	units := []string{"B", "KB", "MB", "GB", "TB"}
	for _, u := range units {
		if size < 1024 {
			if u == "B" {
				return fmt.Sprintf("%.0f %s", size, u)
			}
			return fmt.Sprintf("%.1f %s", size, u)
		}
		size /= 1024
	}
	return fmt.Sprintf("%.1f PB", size)
}

const (
	ansiReset  = "\033[0m"
	ansiBold   = "\033[1m"
	ansiDim    = "\033[2m"
	ansiRed    = "\033[31m"
	ansiGreen  = "\033[32m"
	ansiYellow = "\033[33m"
	ansiCyan   = "\033[36m"
	ansiMag    = "\033[35m"
)

func clearScreen() {
	fmt.Print("\033[2J\033[H")
}

func renderDumpDetail(w io.Writer, stats *DumpStats, diff *DumpDiff) {
	fmt.Fprintf(w, "%s%s%s%s  @ %s%s\n\n", ansiBold, ansiCyan, stats.Container, ansiReset, stats.DumpDate.Format("2006-01-02"), ansiReset)

	fmt.Fprintf(w, "%sFile:  %s%s\n", ansiBold, ansiReset, filepath.Base(stats.Path))
	fmt.Fprintf(w, "%sSize:  %s%s (%d bytes)\n", ansiBold, ansiReset, humanSize(stats.Size), stats.Size)
	fmt.Fprintf(w, "%sLines: %s%d\n", ansiBold, ansiReset, stats.LineCount)
	fmt.Fprintf(w, "%sRoles: %s%d\n", ansiBold, ansiReset, len(stats.Roles))

	var realDBs []string
	for _, db := range stats.DBOrder {
		if db != "(globals)" {
			realDBs = append(realDBs, db)
		}
	}
	dbList := "-"
	if len(realDBs) > 0 {
		dbList = strings.Join(realDBs, ", ")
	}
	fmt.Fprintf(w, "%sDBs:   %s%d  (%s)\n", ansiBold, ansiReset, len(realDBs), dbList)
	fmt.Fprintf(w, "%sTables:%s %d\n", ansiBold, ansiReset, stats.totalTables())
	fmt.Fprintf(w, "%sRows:  %s%d\n\n", ansiBold, ansiReset, stats.totalRows())

	if !stats.looksHealthy() {
		fmt.Fprintf(w, "%s%s⚠ Parse warnings%s\n", ansiBold, ansiYellow, ansiReset)
		for _, wmsg := range stats.Warnings {
			fmt.Fprintf(w, "%s  • %s%s\n", ansiYellow, wmsg, ansiReset)
		}
		fmt.Fprintln(w)
	}

	for _, db := range stats.DBOrder {
		dbstats := stats.Databases[db]
		if db == "(globals)" && len(dbstats.Tables) == 0 {
			continue
		}
		fmt.Fprintf(w, "%s%s  %s%s\n", ansiBold, ansiMag, db, ansiReset)
		var tables []string
		for t := range dbstats.Tables {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		for _, t := range tables {
			fmt.Fprintf(w, "    %-40s %10d rows\n", t, dbstats.Tables[t])
		}
	}

	if diff != nil {
		fmt.Fprintln(w)
		fmt.Fprintln(w, ansiDim+strings.Repeat("─", 60)+ansiReset)
		fmt.Fprintf(w, "%sCompared to previous dump (%s)%s\n", ansiBold, diff.Prev.DumpDate.Format("2006-01-02"), ansiReset)

		sign := "+"
		if diff.SizeDelta < 0 {
			sign = ""
		}
		pctStr := ""
		if diff.HasSizePct {
			pctStr = fmt.Sprintf(" (%s%.1f%%)", sign, diff.SizePct)
		}
		fmt.Fprintf(w, "%sSize change: %s%s%d bytes%s\n", ansiBold, ansiReset, sign, diff.SizeDelta, pctStr)

		if len(diff.NewDatabases) > 0 {
			fmt.Fprintf(w, "%sNew databases: %s%s\n", ansiGreen, strings.Join(diff.NewDatabases, ", "), ansiReset)
		}
		if len(diff.MissingDatabases) > 0 {
			fmt.Fprintf(w, "%s%sMissing databases: %s%s\n", ansiBold, ansiRed, strings.Join(diff.MissingDatabases, ", "), ansiReset)
		}
		if len(diff.NewRoles) > 0 {
			fmt.Fprintf(w, "%sNew roles: %s%s\n", ansiGreen, strings.Join(diff.NewRoles, ", "), ansiReset)
		}
		if len(diff.MissingRoles) > 0 {
			fmt.Fprintf(w, "%sMissing roles: %s%s\n", ansiRed, strings.Join(diff.MissingRoles, ", "), ansiReset)
		}

		if len(diff.Warnings) > 0 {
			fmt.Fprintf(w, "\n%s%s⚠ Irregularities%s\n", ansiBold, ansiRed, ansiReset)
			for _, wmsg := range diff.Warnings {
				fmt.Fprintf(w, "%s  • %s%s\n", ansiRed, wmsg, ansiReset)
			}
		} else {
			fmt.Fprintf(w, "\n%s%s✓ No irregularities detected%s\n", ansiBold, ansiGreen, ansiReset)
		}
	}
}

func renderCleanupPlan(w io.Writer, container string, plan *CleanupPlan, keepCount int) {
	fmt.Fprintf(w, "%s%s%s%s\n", ansiBold, ansiCyan, container, ansiReset)
	fmt.Fprintf(w, "%sPolicy: keep the last %d dump(s), delete the rest%s\n\n", ansiDim, keepCount, ansiReset)
	fmt.Fprintf(w, "%sKeep:   %s%d dump(s)%s\n", ansiGreen, ansiBold, len(plan.Keep), ansiReset)
	removeColor := ansiDim
	if len(plan.Remove) > 0 {
		removeColor = ansiRed
	}
	fmt.Fprintf(w, "%sRemove: %d dump(s)  (%s reclaimed)%s\n\n", removeColor, len(plan.Remove), humanSize(plan.bytesReclaimed()), ansiReset)
	if len(plan.Remove) == 0 {
		fmt.Fprintf(w, "%sNothing to clean up.%s\n", ansiGreen, ansiReset)
		return
	}
	for _, d := range plan.Remove {
		fmt.Fprintf(w, "%s  - %s  (%s)%s\n", ansiRed, filepath.Base(d.Path), humanSize(d.Size), ansiReset)
	}
}

// ---------------------------------------------------------------------
// Non-interactive modes
// ---------------------------------------------------------------------

func printSummary(destination string, w io.Writer) error {
	byContainer, err := scanBackupDir(destination)
	if err != nil {
		return err
	}
	if len(byContainer) == 0 {
		fmt.Fprintf(w, "No dump files found in %s\n", destination)
		return nil
	}

	var containers []string
	for c := range byContainer {
		containers = append(containers, c)
	}
	sort.Strings(containers)

	for _, c := range containers {
		dumps := byContainer[c]
		fmt.Fprintf(w, "%s\n", strings.Repeat("─", 20)+" "+c+" "+strings.Repeat("─", 20))
		latest := dumps[len(dumps)-1]
		var diff *DumpDiff
		if len(dumps) >= 2 {
			diff = diffDumps(dumps[len(dumps)-2], latest)
		}
		renderDumpDetail(w, latest, diff)
		fmt.Fprintln(w)
	}
	return nil
}

func runCleanupCLI(cfg *Config, apply bool, w io.Writer) error {
	byContainer, err := scanBackupDir(cfg.Destination)
	if err != nil {
		return err
	}
	if len(byContainer) == 0 {
		fmt.Fprintf(w, "No dump files found in %s\n", cfg.Destination)
		return nil
	}

	var containers []string
	for c := range byContainer {
		containers = append(containers, c)
	}
	sort.Strings(containers)

	totalRemove := 0
	var totalBytes int64

	for _, c := range containers {
		plan := planCleanup(byContainer[c], cfg.Retention)
		renderCleanupPlan(w, c, plan, cfg.Retention)
		fmt.Fprintln(w)
		totalRemove += len(plan.Remove)
		totalBytes += plan.bytesReclaimed()

		if apply && len(plan.Remove) > 0 {
			errs := applyCleanup(plan)
			if len(errs) > 0 {
				for _, e := range errs {
					fmt.Fprintf(w, "%sFailed: %v%s\n", ansiRed, e, ansiReset)
				}
			} else {
				fmt.Fprintf(w, "%sDeleted %d file(s).%s\n\n", ansiGreen, len(plan.Remove), ansiReset)
			}
		}
	}

	if !apply && totalRemove > 0 {
		fmt.Fprintf(w, "%sDry run: %d file(s) / %s would be deleted. Re-run with -yes to actually delete them.%s\n",
			ansiYellow, totalRemove, humanSize(totalBytes), ansiReset)
	}
	return nil
}

// ---------------------------------------------------------------------
// Interactive menu (line-based, no raw terminal mode required)
// ---------------------------------------------------------------------

func runMenu(cfg *Config) {
	stdin := bufio.NewReader(os.Stdin)

	readLine := func(prompt string) (string, bool) {
		fmt.Print(prompt)
		line, err := stdin.ReadString('\n')
		if err != nil && line == "" {
			return "", false // EOF / closed stdin
		}
		return strings.TrimSpace(line), true
	}

	pause := func() {
		fmt.Print(ansiDim + "\n[Enter to continue] " + ansiReset)
		stdin.ReadString('\n')
	}

	for {
		byContainer, err := scanBackupDir(cfg.Destination)
		if err != nil {
			clearScreen()
			fmt.Printf("%sCould not read destination %s: %v%s\n", ansiRed, cfg.Destination, err, ansiReset)
			pause()
			return
		}

		var containers []string
		for _, c := range cfg.Containers {
			containers = append(containers, c.Name)
		}
		// include any dumps found for containers not (or no longer) in config
		for c := range byContainer {
			found := false
			for _, known := range containers {
				if known == c {
					found = true
					break
				}
			}
			if !found {
				containers = append(containers, c)
			}
		}

		clearScreen()
		fmt.Printf("%s%sbadumsh%s   %s%s%s\n\n", ansiBold, ansiCyan, ansiReset, ansiDim, cfg.Destination, ansiReset)

		for i, c := range containers {
			dumps := byContainer[c]
			status := fmt.Sprintf("%d dump(s)", len(dumps))
			warn := ""
			if len(dumps) == 0 {
				status = "no dumps found"
			} else {
				latest := dumps[len(dumps)-1]
				status += fmt.Sprintf(", latest %s (%s)", latest.DumpDate.Format("2006-01-02"), humanSize(latest.Size))
				if !latest.looksHealthy() {
					warn = ansiYellow + "⚠ " + ansiReset
				}
				if len(dumps) >= 2 {
					d := diffDumps(dumps[len(dumps)-2], latest)
					if d.hasIrregularities() {
						warn = ansiRed + "⚠ " + ansiReset
					}
				}
			}
			fmt.Printf("  %s%d%s) %s%-30s%s %s%s\n", ansiBold, i+1, ansiReset, warn, c, ansiReset, ansiDim, status+ansiReset)
		}

		fmt.Println()
		fmt.Println("  b) run backup now      c) cleanup       r) rescan       q) quit")
		choice, ok := readLine("\n> ")
		if !ok {
			return // stdin closed
		}

		switch strings.ToLower(choice) {
		case "q", "quit", "exit":
			return
		case "r", "":
			continue
		case "b":
			clearScreen()
			fmt.Println(ansiBold + "Running backups..." + ansiReset)
			issues, _ := runBackups(cfg, os.Stdout)
			if len(issues) > 0 {
				fmt.Printf("\n%s%s⚠ %d issue(s) detected:%s\n", ansiBold, ansiRed, len(issues), ansiReset)
				for _, iss := range issues {
					fmt.Printf("%s  • %s%s\n", ansiRed, iss, ansiReset)
				}
			}
			pause()
		case "c":
			cleanupMenu(cfg, byContainer, containers, stdin, readLine, pause)
		default:
			idx, err := strconv.Atoi(choice)
			if err != nil || idx < 1 || idx > len(containers) {
				continue
			}
			containerMenu(containers[idx-1], byContainer[containers[idx-1]], readLine, pause)
		}
	}
}

func containerMenu(container string, dumps []*DumpStats, readLine func(string) (string, bool), pause func()) {
	for {
		clearScreen()
		fmt.Printf("%s%s%s%s\n\n", ansiBold, ansiCyan, container, ansiReset)

		if len(dumps) == 0 {
			fmt.Println("No dumps found for this container.")
			pause()
			return
		}

		for i := len(dumps) - 1; i >= 0; i-- {
			d := dumps[i]
			warn := ""
			if !d.looksHealthy() {
				warn = ansiYellow + "⚠ " + ansiReset
			}
			if i > 0 {
				diff := diffDumps(dumps[i-1], d)
				if diff.hasIrregularities() {
					warn = ansiRed + "⚠ " + ansiReset
				}
			}
			fmt.Printf("  %s%d%s) %s%s  (%s)%s\n", ansiBold, i+1, ansiReset, warn, d.DumpDate.Format("2006-01-02"), humanSize(d.Size), ansiReset)
		}

		fmt.Println("\n  b) back")
		choice, ok := readLine("\n> ")
		if !ok {
			return
		}

		if strings.ToLower(choice) == "b" || strings.ToLower(choice) == "" {
			return
		}
		idx, err := strconv.Atoi(choice)
		if err != nil || idx < 1 || idx > len(dumps) {
			continue
		}
		stats := dumps[idx-1]
		var diff *DumpDiff
		if idx > 1 {
			diff = diffDumps(dumps[idx-2], stats)
		}
		clearScreen()
		renderDumpDetail(os.Stdout, stats, diff)
		pause()
	}
}

func cleanupMenu(cfg *Config, byContainer map[string][]*DumpStats, containers []string, stdin *bufio.Reader, readLine func(string) (string, bool), pause func()) {
	clearScreen()
	fmt.Printf("%s%sCleanup%s  (keep last %d dump(s) per container)\n\n", ansiBold, ansiCyan, ansiReset, cfg.Retention)

	for i, c := range containers {
		fmt.Printf("  %d) %s\n", i+1, c)
	}
	fmt.Println("  a) all containers")
	fmt.Println("  b) back")

	choice, ok := readLine("\n> ")
	if !ok {
		return
	}
	choice = strings.ToLower(choice)
	if choice == "b" || choice == "" {
		return
	}

	var targets []string
	if choice == "a" {
		targets = containers
	} else {
		idx, err := strconv.Atoi(choice)
		if err != nil || idx < 1 || idx > len(containers) {
			return
		}
		targets = []string{containers[idx-1]}
	}

	clearScreen()
	plans := map[string]*CleanupPlan{}
	totalRemove := 0
	for _, c := range targets {
		plan := planCleanup(byContainer[c], cfg.Retention)
		plans[c] = plan
		renderCleanupPlan(os.Stdout, c, plan, cfg.Retention)
		fmt.Println()
		totalRemove += len(plan.Remove)
	}

	if totalRemove == 0 {
		pause()
		return
	}

	confirm, ok := readLine(fmt.Sprintf("%sDelete %d file(s) total? [y/N] %s", ansiBold, totalRemove, ansiReset))
	if !ok || (strings.ToLower(confirm) != "y" && strings.ToLower(confirm) != "yes") {
		fmt.Println("Cancelled.")
		pause()
		return
	}

	for _, c := range targets {
		plan := plans[c]
		if len(plan.Remove) == 0 {
			continue
		}
		errs := applyCleanup(plan)
		if len(errs) > 0 {
			for _, e := range errs {
				fmt.Printf("%sFailed: %v%s\n", ansiRed, e, ansiReset)
			}
		} else {
			fmt.Printf("%sDeleted %d file(s) for %s.%s\n", ansiGreen, len(plan.Remove), c, ansiReset)
		}
	}
	pause()
}

// ---------------------------------------------------------------------
// main
// ---------------------------------------------------------------------

func main() {
	configPath := flag.String("config", "config.yml", "Path to YAML config file")
	initFlag := flag.Bool("init", false, "Write an example config to -config and exit")
	backupFlag := flag.Bool("backup", false, "Run backups + retention once, then exit (good for cron)")
	summaryFlag := flag.Bool("summary", false, "Print a non-interactive report, then exit")
	cleanupFlag := flag.Bool("cleanup", false, "Preview (or apply, with -yes) retention cleanup, then exit")
	yesFlag := flag.Bool("yes", false, "Actually delete files when used with -cleanup (default is a dry run)")
	validateFlag := flag.Bool("validate", false, "Parse and validate the config file, then exit (does not touch the destination dir)")
	flag.Parse()

	if *validateFlag {
		cfg, err := parseConfig(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Could not read config %s: %v\n", *configPath, err)
			os.Exit(1)
		}
		if err := cfg.validate(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("Config OK")
		return
	}

	if *initFlag {
		if err := writeExampleConfig(*configPath); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
		fmt.Printf("Wrote example config to %s - edit it, then run without -init.\n", *configPath)
		return
	}

	cfg, err := parseConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not read config %s: %v\n", *configPath, err)
		fmt.Fprintf(os.Stderr, "Run with -init to write an example config file.\n")
		os.Exit(1)
	}
	if err := cfg.validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	switch {
	case *backupFlag:
		issues, err := runBackups(cfg, os.Stdout)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			notifyNtfy(cfg, "Backup run failed", err.Error(), "high")
			os.Exit(1)
		}
		if len(issues) > 0 {
			msg := strings.Join(issues, "\n")
			fmt.Fprintf(os.Stderr, "%d issue(s) detected:\n%s\n", len(issues), msg)
			notifyNtfy(cfg, fmt.Sprintf("⚠ Backup irregularities (%d)", len(issues)), msg, "high")
			os.Exit(1)
		}
		// Clean run: check in with the dead-man's-switch, if configured.
		pingHeartbeat(cfg)
	case *summaryFlag:
		if err := printSummary(cfg.Destination, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
	case *cleanupFlag:
		if err := runCleanupCLI(cfg, *yesFlag, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "Error:", err)
			os.Exit(1)
		}
	default:
		runMenu(cfg)
	}
}
