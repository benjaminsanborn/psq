package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	zone "github.com/lrstanley/bubblezone"
)

// homeConnectionsSQL counts client sessions by state against max_connections
const homeConnectionsSQL = `SELECT
	count(*),
	current_setting('max_connections')::int,
	count(*) FILTER (WHERE state = 'active'),
	count(*) FILTER (WHERE state = 'idle'),
	count(*) FILTER (WHERE state LIKE 'idle in transaction%'),
	count(*) FILTER (WHERE wait_event_type = 'Lock')
FROM pg_stat_activity
WHERE backend_type = 'client backend'`

// HomeQuery returns the hardcoded Home query
func HomeQuery() Query {
	return Query{
		Name:        "Home",
		Description: "Dashboard: connections, throughput, cache, replication, locks",
		SQL:         homeConnectionsSQL,
	}
}

// IsHomeTab checks if the given query is the Home tab
func IsHomeTab(queryName string) bool {
	return queryName == "Home"
}

// homeBlockingZone is the clickable area of the Home blocked-queries widget
const homeBlockingZone = "home_blocking"

type connStats struct {
	Total, Max, Active, Idle, IdleInTx, Waiting int
}

type cacheStats struct {
	Overall, Heap, Index       float64
	OverallOK, HeapOK, IndexOK bool
}

type replicaInfo struct {
	Name   string
	LagSec float64
	LagOK  bool
	State  string
}

type replStats struct {
	IsReplica    bool
	ReplayLagSec float64
	ReplayOK     bool
	Replicas     []replicaInfo
	Slots        int
	LogicalSlots int
	SlotName     string
	SlotLagBytes int64
	SlotLagOK    bool
}

type blockStats struct {
	Count          int
	BlockerPID     int
	LongestWaitSec int
}

type longestTx struct {
	OK       bool
	PID      int
	Database string
	State    string
	Seconds  int
}

// homeData is everything the Home dashboard reads from the database in one
// refresh. It is fetched off the main goroutine and rendered on it, so the
// commit counter can be turned into a rate against the model's history.
type homeData struct {
	conns     connStats
	commits   float64
	commitsAt time.Time
	commitsOK bool
	cache     cacheStats
	cacheErr  error
	repl      replStats
	replErr   error
	blocked   blockStats
	blockErr  error
	longest   longestTx
	longErr   error
}

// fetchHomeData runs the Home dashboard queries. It must not touch the Model.
// Only a failure of the connections query fails the tab; the other widgets
// show their own errors.
func fetchHomeData(ctx context.Context, db *sql.DB, query string) (homeData, error) {
	var d homeData
	c := &d.conns
	if err := db.QueryRowContext(ctx, tagged(query)).Scan(&c.Total, &c.Max, &c.Active, &c.Idle, &c.IdleInTx, &c.Waiting); err != nil {
		return homeData{}, fmt.Errorf("failed to query connections: %w", err)
	}
	if commits, at, err := GetTransactionCommits(ctx, db); err == nil {
		d.commits, d.commitsAt, d.commitsOK = commits, at, true
	}
	d.cache, d.cacheErr = getCacheStats(ctx, db)
	d.repl, d.replErr = getReplStats(ctx, db)
	d.blocked, d.blockErr = getBlockStats(ctx, db)
	d.longest, d.longErr = getLongestTx(ctx, db)
	return d, nil
}

// GetTransactionCommits queries the database for transaction commits and the current timestamp
func GetTransactionCommits(ctx context.Context, db *sql.DB) (float64, time.Time, error) {
	var commits float64
	var now time.Time
	err := db.QueryRowContext(ctx, tagged("SELECT SUM(xact_commit), NOW() FROM pg_stat_database")).Scan(&commits, &now)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("failed to query transaction commits: %w", err)
	}
	return commits, now, nil
}

func getCacheStats(ctx context.Context, db *sql.DB) (cacheStats, error) {
	var overall, heap, index sql.NullFloat64
	err := db.QueryRowContext(ctx, tagged(`SELECT
		(SELECT sum(blks_hit) * 100.0 / nullif(sum(blks_hit) + sum(blks_read), 0) FROM pg_stat_database),
		(SELECT sum(heap_blks_hit) * 100.0 / nullif(sum(heap_blks_hit) + sum(heap_blks_read), 0) FROM pg_statio_user_tables),
		(SELECT sum(idx_blks_hit) * 100.0 / nullif(sum(idx_blks_hit) + sum(idx_blks_read), 0) FROM pg_statio_user_indexes)`)).
		Scan(&overall, &heap, &index)
	if err != nil {
		return cacheStats{}, err
	}
	return cacheStats{
		Overall: overall.Float64, OverallOK: overall.Valid,
		Heap: heap.Float64, HeapOK: heap.Valid,
		Index: index.Float64, IndexOK: index.Valid,
	}, nil
}

func getReplStats(ctx context.Context, db *sql.DB) (replStats, error) {
	var r replStats
	if err := db.QueryRowContext(ctx, tagged("SELECT pg_is_in_recovery()")).Scan(&r.IsReplica); err != nil {
		return r, err
	}
	if r.IsReplica {
		var lag sql.NullFloat64
		err := db.QueryRowContext(ctx, tagged("SELECT EXTRACT(EPOCH FROM (now() - pg_last_xact_replay_timestamp()))")).Scan(&lag)
		r.ReplayLagSec, r.ReplayOK = lag.Float64, lag.Valid
		return r, err
	}

	// Primary: connected standbys first, then replication slots
	if rows, err := db.QueryContext(ctx, tagged(`
		SELECT coalesce(nullif(application_name, ''), host(client_addr)::text, pid::text),
			EXTRACT(EPOCH FROM coalesce(replay_lag, write_lag)), state
		FROM pg_stat_replication
		ORDER BY 1`)); err == nil {
		for rows.Next() {
			var ri replicaInfo
			var lag sql.NullFloat64
			if rows.Scan(&ri.Name, &lag, &ri.State) == nil {
				ri.LagSec, ri.LagOK = lag.Float64, lag.Valid
				r.Replicas = append(r.Replicas, ri)
			}
		}
		rows.Close()
	}

	var name sql.NullString
	var lagBytes sql.NullInt64
	err := db.QueryRowContext(ctx, tagged(`
		SELECT count(*) OVER (), count(*) FILTER (WHERE slot_type = 'logical') OVER (), slot_name,
			pg_wal_lsn_diff(pg_current_wal_lsn(), coalesce(confirmed_flush_lsn, restart_lsn))::bigint AS lag
		FROM pg_replication_slots
		ORDER BY lag DESC NULLS LAST
		LIMIT 1`)).Scan(&r.Slots, &r.LogicalSlots, &name, &lagBytes)
	if err == nil {
		r.SlotName = name.String
		r.SlotLagBytes, r.SlotLagOK = lagBytes.Int64, lagBytes.Valid
	}
	// No slots, or no permission to read them, is not an error
	return r, nil
}

// getBlockStats counts lock waiters and names the busiest root blocker: one
// that isn't itself waiting, when there is one
func getBlockStats(ctx context.Context, db *sql.DB) (blockStats, error) {
	var b blockStats
	var blocker sql.NullInt64
	err := db.QueryRowContext(ctx, tagged(`
		WITH waiting AS (SELECT DISTINCT pid FROM pg_locks WHERE NOT granted),
		blockers AS (SELECT unnest(pg_blocking_pids(pid)) AS pid FROM waiting)
		SELECT
			(SELECT count(*) FROM waiting),
			(SELECT pid FROM blockers GROUP BY pid
				ORDER BY pid IN (SELECT pid FROM waiting), count(*) DESC LIMIT 1),
			(SELECT coalesce(max(EXTRACT(EPOCH FROM now() - a.state_change))::int, 0)
				FROM pg_stat_activity a JOIN waiting w USING (pid))`)).
		Scan(&b.Count, &blocker, &b.LongestWaitSec)
	b.BlockerPID = int(blocker.Int64)
	return b, err
}

func getLongestTx(ctx context.Context, db *sql.DB) (longestTx, error) {
	var t longestTx
	var dbName, state sql.NullString
	err := db.QueryRowContext(ctx, tagged(`
		SELECT pid, datname, state, EXTRACT(EPOCH FROM now() - xact_start)::int
		FROM pg_stat_activity
		WHERE xact_start IS NOT NULL
			AND backend_type = 'client backend'
			AND application_name <> '`+applicationName+`'
		ORDER BY xact_start
		LIMIT 1`)).Scan(&t.PID, &dbName, &state, &t.Seconds)
	if err == sql.ErrNoRows {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	t.OK, t.Database, t.State = true, dbName.String, state.String
	return t, nil
}

// renderHome folds a Home refresh into the commit-rate history and renders
// the dashboard. Call it only from the main goroutine.
func (m *Model) renderHome(data homeData) string {
	if data.commitsOK {
		// Commits per second, using DB timestamps for accurate elapsed time.
		// The first sample only sets the baseline.
		if m.lastCommits > 0 && !m.lastCommitTime.IsZero() {
			if elapsed := data.commitsAt.Sub(m.lastCommitTime).Seconds(); elapsed > 0 {
				rate := (data.commits - m.lastCommits) / elapsed
				if rate < 0 {
					rate = 0 // stats reset
				}
				m.sparklineData.AddPoint(rate, data.commitsAt)
			}
		}
		m.lastCommits = data.commits
		m.lastCommitTime = data.commitsAt
	}
	return RenderHomeDashboard(data, m.sparklineData, m.width)
}

// RenderHomeDashboard lays the widgets out in two columns, or one on narrow
// terminals
func RenderHomeDashboard(d homeData, spark *SparklineData, width int) string {
	total := width - 2 // one cell of margin each side
	const gap = 3
	twoCol := total >= 72
	colW := total
	if twoCol {
		colW = (total - gap) / 2
	}
	inner := colW - 4

	type widget struct {
		title  string
		lines  []string
		border lipgloss.Color
		titleC lipgloss.Color
		zoneID string
	}
	w := func(title string, lines []string) widget {
		return widget{title: title, lines: lines, border: colBorder, titleC: colBright}
	}

	blocked := w("Blocked queries", blockedLines(d))
	blocked.zoneID = homeBlockingZone
	if d.blockErr == nil && d.blocked.Count > 0 {
		blocked.border, blocked.titleC = colRed, colRed
	}
	replTitle := "Replication lag"
	if !d.repl.IsReplica && len(d.repl.Replicas) == 0 && d.repl.Slots > 0 {
		replTitle = "Replication slots"
	}

	rows := [][2]widget{
		{w("Connections", connectionLines(d.conns, inner)), w("Transactions/sec", tpsLines(spark, d.commitsOK, inner))},
		{w("Cache hit ratio", cacheLines(d, inner)), w(replTitle, replLines(d, inner))},
		{blocked, w("Longest transaction", longestLines(d))},
	}

	render := func(wd widget, minLines int) string {
		box := renderBox(wd.title, wd.lines, colW, minLines, wd.border, wd.titleC)
		if wd.zoneID != "" {
			box = zone.Mark(wd.zoneID, box)
		}
		return box
	}

	var out []string
	for _, r := range rows {
		if !twoCol {
			out = append(out, indent(render(r[0], 0)), indent(render(r[1], 0)))
			continue
		}
		h := max(len(r[0].lines), len(r[1].lines))
		row := lipgloss.JoinHorizontal(lipgloss.Top, render(r[0], h), strings.Repeat(" ", gap), render(r[1], h))
		out = append(out, indent(row))
	}
	return "\n" + strings.Join(out, "\n")
}

// indent shifts every line of s right by one cell
func indent(s string) string {
	return " " + strings.ReplaceAll(s, "\n", "\n ")
}

func connectionLines(c connStats, inner int) []string {
	label := fmt.Sprintf(" %d / %d", c.Total, c.Max)
	frac := 0.0
	if c.Max > 0 {
		frac = float64(c.Total) / float64(c.Max)
	}
	fill := colBlue
	switch {
	case frac >= 0.95:
		fill = colRed
	case frac >= 0.8:
		fill = colGold
	}
	barW := min(inner-len(label), 40)

	num := func(n int, warn lipgloss.Color) string {
		if n > 0 && warn != "" {
			return fg(warn).Render(fmt.Sprint(n))
		}
		return stBright.Render(fmt.Sprint(n))
	}
	return []string{
		renderMeter(frac, barW, fill) + stBright.Render(label),
		stDim.Render("active ") + num(c.Active, "") +
			stDim.Render("   idle ") + num(c.Idle, "") +
			stDim.Render("   idle in tx ") + num(c.IdleInTx, colGold),
		stDim.Render("waiting on a lock ") + num(c.Waiting, colRed),
	}
}

// sparkBlocks are the eighth-height steps used by the throughput chart
var sparkBlocks = []rune(" ▁▂▃▄▅▆▇█")

func tpsLines(s *SparklineData, ok bool, inner int) []string {
	if !ok {
		return []string{"", "", stDim.Render("unavailable")}
	}
	if s == nil || len(s.Values) == 0 {
		return []string{"", "", stDim.Render("collecting…")}
	}
	vals := s.Values
	if len(vals) > inner {
		vals = vals[len(vals)-inner:]
	}
	peak, sum := 0.0, 0.0
	for _, v := range vals {
		peak = max(peak, v)
		sum += v
	}

	// Two rows tall: 16 levels, newest sample on the right
	top := make([]rune, inner)
	bottom := make([]rune, inner)
	for i := range top {
		top[i], bottom[i] = ' ', ' '
	}
	off := inner - len(vals)
	for i, v := range vals {
		level := 0
		if peak > 0 {
			level = int(v/peak*16 + 0.5)
			if level == 0 && v > 0 {
				level = 1
			}
		}
		bottom[off+i] = sparkBlocks[min(level, 8)]
		top[off+i] = sparkBlocks[max(level-8, 0)]
	}
	gold := fg(colGold)
	now := vals[len(vals)-1]
	avg := sum / float64(len(vals))
	return []string{
		gold.Render(string(top)),
		gold.Render(string(bottom)),
		stDim.Render("now ") + lipgloss.NewStyle().Bold(true).Foreground(colBright).Render(formatRate(now)+"/s") +
			stDim.Render("    avg ") + stText.Render(formatRate(avg)+"/s"),
	}
}

func cacheLines(d homeData, inner int) []string {
	c := d.cache
	if d.cacheErr != nil || !c.OverallOK {
		return []string{stDim.Render("N/A"), ""}
	}
	pct := fmt.Sprintf("%.1f%%", c.Overall)
	color := ratioColor(c.Overall)
	barW := min(inner-len(pct)-2, 40)
	part := func(label string, v float64, ok bool) string {
		if !ok {
			return stDim.Render(label + " –")
		}
		return stDim.Render(label+" ") + stText.Render(fmt.Sprintf("%.1f%%", v))
	}
	return []string{
		lipgloss.NewStyle().Bold(true).Foreground(color).Render(pct) + "  " + renderMeter(c.Overall/100, barW, color),
		part("heap", c.Heap, c.HeapOK) + "   " + part("index", c.Index, c.IndexOK),
	}
}

func ratioColor(pct float64) lipgloss.Color {
	switch {
	case pct >= 99:
		return colGreen
	case pct >= 95:
		return colGold
	default:
		return colRed
	}
}

func lagColor(sec float64) lipgloss.Color {
	switch {
	case sec < 1:
		return colGreen
	case sec <= 10:
		return colGold
	default:
		return colRed
	}
}

func replLines(d homeData, inner int) []string {
	r := d.repl
	if d.replErr != nil {
		return []string{stDim.Render("unavailable")}
	}
	if r.IsReplica {
		if !r.ReplayOK {
			return []string{stDim.Render("standby · no replay yet")}
		}
		return []string{
			stDim.Render("replay lag ") + lipgloss.NewStyle().Bold(true).Foreground(lagColor(r.ReplayLagSec)).Render(formatLag(r.ReplayLagSec)),
			stDim.Render("this server is a standby"),
		}
	}

	if len(r.Replicas) > 0 {
		const maxRows = 3
		nameW := 0
		for _, ri := range r.Replicas {
			nameW = max(nameW, lipgloss.Width(ri.Name))
		}
		nameW = min(nameW, max(inner-20, 8))
		var lines []string
		for i, ri := range r.Replicas {
			if i == maxRows {
				lines = append(lines, stDim.Render(fmt.Sprintf("+%d more", len(r.Replicas)-maxRows)))
				break
			}
			lag := stDim.Render(fmt.Sprintf("%-6s", "–"))
			if ri.LagOK {
				lag = lipgloss.NewStyle().Bold(true).Foreground(lagColor(ri.LagSec)).Render(fmt.Sprintf("%-6s", formatLag(ri.LagSec)))
			}
			stateColor := colGold
			if ri.State == "streaming" {
				stateColor = colGreen
			}
			name := padRight(truncate(ri.Name, nameW), nameW)
			lines = append(lines, stText.Render(name)+"   "+lag+"  "+fg(stateColor).Render(ri.State))
		}
		return lines
	}

	if r.Slots == 0 {
		return []string{stDim.Render("no standbys or replication slots")}
	}
	summary := fmt.Sprintf("%d slots", r.Slots)
	if r.LogicalSlots > 0 {
		summary += fmt.Sprintf(" (%d logical)", r.LogicalSlots)
	}
	if !r.SlotLagOK {
		return []string{stDim.Render(summary), stDim.Render("no lag data")}
	}
	color := colGreen
	switch {
	case r.SlotLagBytes >= 100<<20:
		color = colRed
	case r.SlotLagBytes >= 1<<20:
		color = colGold
	}
	return []string{
		lipgloss.NewStyle().Bold(true).Foreground(color).Render(formatBytes(int(r.SlotLagBytes))+" behind") +
			stDim.Render(" · ") + stText.Render(r.SlotName),
		stDim.Render(summary),
	}
}

func blockedLines(d homeData) []string {
	hint := stDim.Render("press ") + stKey.Render("b") + stDim.Render(" for the lock tree")
	if d.blockErr != nil {
		return []string{fg(colRed).Render("unavailable"), stDim.Render(truncate(d.blockErr.Error(), 60))}
	}
	b := d.blocked
	if b.Count == 0 {
		return []string{fg(colGreen).Render("✓ nothing waiting on a lock"), hint}
	}
	red := lipgloss.NewStyle().Foreground(colRed)
	head := red.Bold(true).Render(fmt.Sprint(b.Count)) + red.Render(" waiting")
	if b.BlockerPID > 0 {
		head += red.Render(fmt.Sprintf(" on pid %d", b.BlockerPID))
	}
	if b.LongestWaitSec > 0 {
		head += stDim.Render(" · up to ") + stText.Render(compactDuration(b.LongestWaitSec))
	}
	return []string{head, hint}
}

func longestLines(d homeData) []string {
	if d.longErr != nil {
		return []string{stDim.Render("unavailable"), ""}
	}
	t := d.longest
	if !t.OK {
		return []string{fg(colGreen).Render("✓ no open transactions"), ""}
	}
	color := colGreen
	switch {
	case t.Seconds >= 300:
		color = colRed
	case t.Seconds >= 10:
		color = colGold
	}
	head := lipgloss.NewStyle().Bold(true).Foreground(color).Render(compactDuration(t.Seconds)) +
		stDim.Render("   pid ") + stText.Render(fmt.Sprint(t.PID))
	if t.Database != "" {
		head += stDim.Render(" · ") + stText.Render(t.Database)
	}
	stateColor := colDim
	switch {
	case strings.HasPrefix(t.State, "idle in transaction (aborted)"):
		stateColor = colRed
	case strings.HasPrefix(t.State, "idle in transaction"):
		stateColor = colGold
	case t.State == "active":
		stateColor = colGreen
	}
	return []string{head, fg(stateColor).Render(t.State)}
}

// formatRate renders a per-second rate: one decimal below 100, then grouped integers
func formatRate(v float64) string {
	if v < 100 {
		return fmt.Sprintf("%.1f", v)
	}
	return groupThousands(int64(v + 0.5))
}

func groupThousands(n int64) string {
	s := fmt.Sprint(n)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return s
}

func formatLag(sec float64) string {
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	return compactDuration(int(sec))
}

// compactDuration formats seconds as "45s", "2m16s" or "3h05m"
func compactDuration(sec int) string {
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	default:
		return fmt.Sprintf("%dh%02dm", sec/3600, (sec%3600)/60)
	}
}

// SparklineData holds the transaction commit data over time
type SparklineData struct {
	Values     []float64
	Timestamps []time.Time
	MaxPoints  int
}

// NewSparklineData creates a new sparkline data structure
func NewSparklineData(maxPoints int) *SparklineData {
	return &SparklineData{
		Values:     make([]float64, 0, maxPoints),
		Timestamps: make([]time.Time, 0, maxPoints),
		MaxPoints:  maxPoints,
	}
}

// AddPoint adds a new data point to the sparkline
func (s *SparklineData) AddPoint(value float64, timestamp time.Time) {
	s.Values = append(s.Values, value)
	s.Timestamps = append(s.Timestamps, timestamp)

	// Keep only the last MaxPoints
	if len(s.Values) > s.MaxPoints {
		s.Values = s.Values[1:]
		s.Timestamps = s.Timestamps[1:]
	}
}

// formatBytes formats byte counts into human-readable form
func formatBytes(bytes int) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(bytes)/float64(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// formatDuration formats seconds into human-readable duration
func formatDuration(seconds int) string {
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	minutes := seconds / 60
	secs := seconds % 60
	if minutes < 60 {
		if secs == 0 {
			return fmt.Sprintf("%dm", minutes)
		}
		return fmt.Sprintf("%dm %ds", minutes, secs)
	}
	hours := minutes / 60
	mins := minutes % 60
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, mins)
}
