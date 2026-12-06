// backfill.go is the COROS half of the chunked background backfill contract
// (devops#1010, epic devops#1004 T06): provider.BackfillSyncer over the
// extended/historical activity windows and the batch health window.
//
// Activities walk semantics (the recent scan's rules, made resumable):
//
//   - the walk runs newest→oldest over the vendor list and NEVER treats an
//     already-stored activity as a coverage proof — existence only skips the
//     re-fetch (历史扫描越过已存在活动). The opaque checkpoint records the day of
//     the last PROCESSED item: strictly newer days are skipped without a
//     probe, the checkpoint day itself is re-probed (a budget stop can split
//     a day), older days are processed.
//   - one chunk fetches at most budget.MaxActivityFetches missing details,
//     then checkpoints and yields — the executor's lease is released between
//     chunks, so new trainings/webhooks jump the queue.
//   - the walk ends at the vendor list's end or a PROVEN-ordered crossing of
//     the window's lower boundary (same proof rule as the recent scan). A
//     completion reconciliation then re-walks the list for in-window items
//     still missing from the store (mid-list backfills, webhook races) and
//     fetches what the remaining budget allows; leftovers reset the
//     checkpoint so the next chunk re-probes from the top instead of marking
//     a holed window done (对账复用，不假完成).
//
// Health is one batch request: the vendor returns one fixed window per call,
// so a chunk is the whole item regardless of day budget — COROS only ever
// declares the days that batch actually returned (只声明实际可得范围).
package coros

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/zhaochy1990/stride/internal/logging"
	"github.com/zhaochy1990/stride/internal/provider"
	"go.uber.org/zap"
)

// backfillMaxListPages bounds one chunk's list walk. The walk stops at the
// budget or the window boundary long before this in any healthy account;
// reaching the bound means pathological feed content and surfaces as an error
// instead of an unbounded crawl.
const backfillMaxListPages = 2000

// The COROS adapter carries the chunked backfill contract (devops#1010).
var _ provider.BackfillSyncer = (*Provider)(nil)

const (
	cpActPrefix         = "coros:v1:cp:act:done="
	cpActWithPagePrefix = "coros:v2:cp:act:done="
)

type backfillCheckpoint struct {
	day             string
	page            int
	headFingerprint string
	pageFingerprint string
}

func (c backfillCheckpoint) encode() string {
	if c.day == "" {
		return ""
	}
	if c.page == 0 {
		return cpActPrefix + c.day
	}
	return fmt.Sprintf("%s%s:%d:%s:%s", cpActWithPagePrefix, c.day, c.page, c.headFingerprint, c.pageFingerprint)
}

func parseActCheckpoint(cp string) backfillCheckpoint {
	if day, ok := strings.CutPrefix(cp, cpActPrefix); ok {
		if _, err := time.Parse(time.DateOnly, day); err == nil {
			return backfillCheckpoint{day: day}
		}
	}
	encoded, ok := strings.CutPrefix(cp, cpActWithPagePrefix)
	if !ok {
		return backfillCheckpoint{}
	}
	fields := strings.Split(encoded, ":")
	if _, err := time.Parse(time.DateOnly, fields[0]); err != nil {
		return backfillCheckpoint{}
	}
	checkpoint := backfillCheckpoint{day: fields[0]}
	if len(fields) == 4 {
		page, err := strconv.Atoi(fields[1])
		if err == nil && page > 2 && page <= backfillMaxListPages &&
			len(fields[2]) == sha256.Size*2 && len(fields[3]) == sha256.Size*2 {
			checkpoint.page, checkpoint.headFingerprint, checkpoint.pageFingerprint = page, fields[2], fields[3]
		}
	}
	return checkpoint
}

// SyncBackfillRange executes one bounded chunk of the requested channels.
func (p *Provider) SyncBackfillRange(ctx context.Context, user string, opts provider.BackfillRangeOptions, progress provider.ProgressCallback) (provider.BackfillRangeReport, error) {
	client, err := p.clientFor(ctx, user)
	if err != nil {
		return provider.BackfillRangeReport{}, err
	}
	client.EnableRateLimit(provider.DetailJobs(opts.Jobs))

	var rep provider.BackfillRangeReport
	if opts.Activities != nil {
		r, err := p.backfillActivities(ctx, client, user, *opts.Activities, opts.ActivitiesCheckpoint, opts.RejectedActivityIDs, opts.Budget, opts.Jobs, progress)
		if err != nil {
			if !isRangeRejection(err) {
				rep.Activities = r
				return rep, err
			}
			r = &provider.ChannelBackfillReport{Done: true, Rejected: true, GapEvents: []provider.RangeGap{provider.RejectedRange(*opts.Activities, err)}}
		}
		rep.Activities = r
	}
	if opts.Health != nil {
		r, err := p.backfillHealth(ctx, client, user, *opts.Health)
		if err != nil {
			if !isRangeRejection(err) {
				return rep, err
			}
			r = &provider.ChannelBackfillReport{Done: true, Rejected: true, GapEvents: []provider.RangeGap{provider.RejectedRange(*opts.Health, err)}}
		}
		rep.Health = r
	}
	return rep, nil
}

// backfillCandidate is one process-candidate of the chunk walk.
type backfillCandidate struct {
	item listItem
	day  string // "" = undated (the detail decides)
}

type backfillPage struct {
	number   int
	firstDay string
	items    []listItem
}

type backfillWalk struct {
	candidates      []backfillCandidate
	lastSeenDay     string
	ended           bool
	head            []listItem
	page, preceding backfillPage
}

type backfillStart struct {
	page        int
	items, head []listItem
}

func fingerprintBackfillPage(items []listItem) string {
	h := sha256.New()
	for _, item := range items {
		fmt.Fprintf(h, "%q %q %d\n", item.LabelID, item.Date, item.SportType)
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (w *backfillWalk) remember(page int, items []listItem) {
	if len(items) != rangePageSize {
		return
	}
	day, _ := listShanghaiDay(items[0])
	if day != w.page.firstDay {
		w.preceding = w.page
	}
	w.page = backfillPage{number: page, firstDay: day, items: items}
}

func (w backfillWalk) checkpoint(scannedThrough string) backfillCheckpoint {
	cp := backfillCheckpoint{day: scannedThrough}
	if scannedThrough == "" || len(w.head) != rangePageSize {
		return cp
	}
	for _, page := range []backfillPage{w.page, w.preceding} {
		if page.number > 2 && page.firstDay > scannedThrough {
			cp.page = page.number
			cp.headFingerprint = fingerprintBackfillPage(w.head)
			cp.pageFingerprint = fingerprintBackfillPage(page.items)
			return cp
		}
	}
	return cp
}

func readBackfillActivityPage(ctx context.Context, client *Client, page int) ([]listItem, error) {
	raw, err := client.ListActivities(ctx, page, rangePageSize)
	if err != nil {
		return nil, err
	}
	return parseListPage(raw)
}

func readBackfillStart(ctx context.Context, client *Client, checkpoint backfillCheckpoint) (backfillStart, error) {
	if checkpoint.page == 0 {
		return backfillStart{page: 1}, nil
	}
	head, err := readBackfillActivityPage(ctx, client, 1)
	if err != nil {
		return backfillStart{}, err
	}
	first := backfillStart{page: 1, items: head, head: head}
	if fingerprintBackfillPage(head) != checkpoint.headFingerprint {
		return first, nil
	}
	overlap, err := readBackfillActivityPage(ctx, client, checkpoint.page)
	if isRangeRejection(err) {
		return first, nil
	}
	if err != nil {
		return backfillStart{}, err
	}
	if len(overlap) == rangePageSize && fingerprintBackfillPage(overlap) == checkpoint.pageFingerprint {
		firstDay, dated := listShanghaiDay(overlap[0])
		if dated && firstDay > checkpoint.day {
			return backfillStart{page: checkpoint.page, items: overlap, head: head}, nil
		}
	}
	return first, nil
}

// backfillActivities runs one activities chunk: walk → process (skip existing
// / fetch missing ≤ budget) → optional completion reconcile.
func (p *Provider) backfillActivities(ctx context.Context, client *Client, user string, win provider.DayWindow, checkpoint string, rejectedIDs map[string]bool, budget provider.BackfillBudget, jobs int, progress provider.ProgressCallback) (*provider.ChannelBackfillReport, error) {
	if rejectedIDs == nil {
		rejectedIDs = make(map[string]bool)
	}
	maxFetches := budget.MaxActivityFetches
	if maxFetches <= 0 {
		maxFetches = provider.DefaultBackfillActivityFetches
	}
	var deadline time.Time
	if budget.Soft > 0 {
		deadline = time.Now().Add(budget.Soft)
	}
	parsed := parseActCheckpoint(checkpoint)
	doneThrough := parsed.day
	// resetToTop marks the overflow reset: the next chunk re-probes the whole
	// window, so the returned checkpoint clears entirely.
	resetToTop := false

	start, err := readBackfillStart(ctx, client, parsed)
	if err != nil {
		return nil, err
	}
	walk, err := p.walkBackfillActivities(ctx, client, user, win, doneThrough, rejectedIDs, maxFetches, deadline, start)
	if err != nil {
		return nil, err
	}
	// Phase 2: fetch + commit the chunk's missing details through the same
	// ordered fenced path the recent scan uses. Permanently rejected items
	// become gap events; any other failure fails the chunk (the retry resumes
	// from the persisted checkpoint — committed rows re-probe as existing).
	var gapEvents []provider.RangeGap
	fetched := 0
	if len(walk.candidates) > 0 {
		committed, commitErr := fetchBackfillCandidates(ctx, p, client, user, walk.candidates, jobs, progress, win, &gapEvents)
		fetched = committed + len(gapEvents)
		if commitErr != nil {
			// The committed prefix is durable in the store; the retry re-probes
			// it as existing. No report on failure — the executor must not
			// persist a checkpoint past an uncommitted gap.
			return &provider.ChannelBackfillReport{Checkpoint: checkpoint, GapEvents: gapEvents}, commitErr
		}
	}

	provider.RememberRejectedActivities(rejectedIDs, gapEvents)

	advanced := fetched > 0 || walk.lastSeenDay != doneThrough || len(gapEvents) > 0

	// Phase 3: completion reconciliation — only once the walk reached the
	// list end / proven boundary. Re-walk for in-window items still missing
	// from the store (mid-list backfills, webhook-written rows moving).
	if walk.ended {
		missing, err := p.reconcileBackfillRange(ctx, client, user, win, rejectedIDs)
		if err != nil {
			return &provider.ChannelBackfillReport{Checkpoint: checkpoint, GapEvents: gapEvents}, err
		}
		overflow := len(missing) > maxFetches-fetched
		if overflow {
			resetToTop = true
			// More backfill than the budget allows: do NOT claim the window
			// done — reset the checkpoint so the next chunk re-probes the
			// whole window (existence skips what exists; nothing re-downloads).
			doneThrough = ""
			advanced = true
		} else if len(missing) > 0 {
			priorGaps := len(gapEvents)
			committed, commitErr := fetchBackfillCandidates(ctx, p, client, user, missing, jobs, progress, win, &gapEvents)
			fetched += committed + len(gapEvents) - priorGaps
			if commitErr != nil {
				return &provider.ChannelBackfillReport{Checkpoint: checkpoint, GapEvents: gapEvents}, commitErr
			}
		}
		if !overflow {
			// The window is walked and reconciled with every in-window item
			// either stored or gap-recorded: the channel is complete — also
			// after a checkpoint reset whose follow-up chunk finds nothing
			// left (the reset's "re-probe everything" pass).
			return &provider.ChannelBackfillReport{
				Done: true, Advanced: true, Fetches: fetched, GapEvents: gapEvents,
			}, nil
		}
	}

	scannedThrough := walk.lastSeenDay
	if doneThrough != "" && (scannedThrough == "" || scannedThrough > doneThrough) {
		scannedThrough = doneThrough
	}
	if resetToTop {
		// The overflow reset: the next chunk must re-probe the WHOLE window
		// (existence skips stored rows), so the checkpoint clears entirely.
		scannedThrough = ""
	}
	return &provider.ChannelBackfillReport{
		Checkpoint:     walk.checkpoint(scannedThrough).encode(),
		ScannedThrough: scannedThrough,
		Advanced:       advanced,
		Fetches:        fetched,
		GapEvents:      gapEvents,
	}, nil
}

func (p *Provider) walkBackfillActivities(ctx context.Context, client *Client, user string, win provider.DayWindow, doneThrough string, rejectedIDs map[string]bool, maxFetches int, deadline time.Time, start backfillStart) (backfillWalk, error) {
	walk := backfillWalk{lastSeenDay: doneThrough, head: start.head}
	seenLabels := map[string]bool{}
	ordered := true
	previousDay := ""
	belowBoundary := false
	for page := start.page; page <= backfillMaxListPages; page++ {
		if !deadline.IsZero() && time.Now().After(deadline) {
			break
		}
		items := start.items
		start.items = nil
		if items == nil {
			var err error
			items, err = readBackfillActivityPage(ctx, client, page)
			if err != nil {
				return walk, err
			}
		}
		if page == 1 {
			walk.head = items
		}
		for _, item := range items {
			day, dated := listShanghaiDay(item)
			ordered = ordered && dated && (previousDay == "" || day <= previousDay)
			if dated {
				previousDay = day
				belowBoundary = belowBoundary || day < win.From
			}
			if !ordered && start.page > 1 {
				first := backfillStart{page: 1, items: start.head, head: start.head}
				return p.walkBackfillActivities(ctx, client, user, win, doneThrough, rejectedIDs, maxFetches, deadline, first)
			}
			if !isKnownSportCode(item.SportType) || seenLabels[item.LabelID] {
				continue
			}
			if dated && (day < win.From || day > win.To || (doneThrough != "" && day > doneThrough)) {
				continue
			}
			seenLabels[item.LabelID] = true
			if !rejectedIDs[item.LabelID] {
				exists, err := p.store.ActivityExists(ctx, user, item.LabelID)
				if err != nil {
					return walk, err
				}
				if !exists {
					if len(walk.candidates) >= maxFetches {
						continue
					}
					walk.candidates = append(walk.candidates, backfillCandidate{item: item, day: day})
				}
			}
			if dated {
				walk.lastSeenDay = day
			}
		}
		if ordered {
			walk.remember(page, items)
		} else {
			walk.page, walk.preceding = backfillPage{}, backfillPage{}
		}
		if (ordered && belowBoundary) || len(items) < rangePageSize {
			walk.ended = true
			break
		}
		if len(walk.candidates) >= maxFetches {
			break
		}
	}
	return walk, nil
}

// fetchBackfillCandidates fetches and commits one candidate batch through the
// shared ordered path, appending permanent-rejection gap events.
func fetchBackfillCandidates(ctx context.Context, p *Provider, client *Client, user string, candidates []backfillCandidate, jobs int, progress provider.ProgressCallback, win provider.DayWindow, gapEvents *[]provider.RangeGap) (int, error) {
	orderedItems := make([]listItem, len(candidates))
	for i, c := range candidates {
		orderedItems[i] = c.item
	}
	res := &provider.SyncResult{}
	skip := func(item listItem, err error) {
		day, ok := listShanghaiDay(item)
		if !ok {
			day = win.To
		}
		*gapEvents = append(*gapEvents, provider.RangeGap{
			From: day, To: day,
			Kind: provider.RangeGapUnavailable, ActivityID: item.LabelID, Reason: fmt.Sprintf("activity %s permanently rejected by provider: %v", item.LabelID, err),
		})
		logging.Default().Warn("coros: backfill records permanent activity gap",
			zap.String("user", user), zap.String("label_id", item.LabelID), zap.Error(err))
	}
	committed, commitErr := p.fetchDetailsOrdered(ctx, client, user, orderedItems, provider.DetailJobs(jobs), progress, res, skip)
	return len(committed), commitErr
}

// reconcileBackfillRange re-walks the FULL vendor list (to its end or a
// proven below-boundary page — no head shortcut) and returns the in-window
// items still missing from the store. This is the completion honesty gate: a
// mid-list backfill at any depth must be found before the channel may report
// done (对账不漏深处分页补传).
func (p *Provider) reconcileBackfillRange(ctx context.Context, client *Client, user string, win provider.DayWindow, rejectedIDs map[string]bool) ([]backfillCandidate, error) {
	var missing []backfillCandidate
	seen := map[string]bool{}
	prevDay := ""
	ordered := true
	belowBoundary := false
	for page := 1; page <= backfillMaxListPages; page++ {
		dataList, err := readBackfillActivityPage(ctx, client, page)
		if err != nil {
			return nil, err
		}
		if len(dataList) == 0 {
			return missing, nil
		}
		for _, item := range dataList {
			if !isKnownSportCode(item.SportType) {
				continue
			}
			day, dated := listShanghaiDay(item)
			if dated {
				if prevDay != "" && day > prevDay {
					ordered = false
				}
				prevDay = day
				if day < win.From {
					belowBoundary = true
				}
			} else {
				ordered = false
			}
			if dated && (day < win.From || day > win.To) {
				continue
			}
			if seen[item.LabelID] || rejectedIDs[item.LabelID] {
				continue
			}
			seen[item.LabelID] = true
			exists, err := p.store.ActivityExists(ctx, user, item.LabelID)
			if err != nil {
				return nil, err
			}
			if !exists {
				missing = append(missing, backfillCandidate{item: item, day: day})
			}
		}
		if ordered && belowBoundary {
			return missing, nil // proven: nothing older is in-window
		}
		if len(dataList) < rangePageSize {
			return missing, nil
		}
	}
	return nil, fmt.Errorf("coros: backfill reconcile exceeded %d pages", backfillMaxListPages)
}

// backfillHealth runs the whole health item in one chunk: the batch endpoint
// is a single request returning a fixed window — a day budget would only
// re-download the same batch. The channel completes in this chunk; the
// executor derives observed days and gaps from the store (the range report's
// own gap/observed accounting is intentionally dropped — storage is the
// coverage truth for backfill channels).
func (p *Provider) backfillHealth(ctx context.Context, client *Client, user string, win provider.DayWindow) (*provider.ChannelBackfillReport, error) {
	rep, err := p.rangeHealth(ctx, client, user, win)
	if err != nil {
		return nil, err
	}
	return &provider.ChannelBackfillReport{
		Done: true, Advanced: true, DaysWalked: rep.Count, GapEvents: rep.Gaps,
	}, nil
}
