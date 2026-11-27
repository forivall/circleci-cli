// Copyright (c) 2026 Circle Internet Services, Inc.
//
// Permission is hereby granted, free of charge, to any person obtaining a copy
// of this software and associated documentation files (the "Software"), to deal
// in the Software without restriction, including without limitation the rights
// to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
// copies of the Software, and to permit persons to whom the Software is
// furnished to do so, subject to the following conditions:
//
// The above copyright notice and this permission notice shall be included in
// all copies or substantial portions of the Software.
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
// IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
// FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
// AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
// LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
// SOFTWARE.
//
// SPDX-License-Identifier: MIT

package run

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/MakeNowJust/heredoc"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	clierrors "github.com/CircleCI-Public/circleci-cli/clikit/errors"
	"github.com/CircleCI-Public/circleci-cli/clikit/iostream"
	"github.com/CircleCI-Public/circleci-cli/internal/apiclient"
	"github.com/CircleCI-Public/circleci-cli/internal/cmdutil"
	"github.com/CircleCI-Public/circleci-cli/internal/gitremote"
	"github.com/CircleCI-Public/circleci-cli/internal/termrender"
	"github.com/CircleCI-Public/circleci-cli/internal/ui"
)

// defaultSHAWaitDuration is the maximum time to wait for a run matching a
// given SHA to appear. CIRCLE_SHA_WAIT_MS overrides this for testing.
const defaultSHAWaitDuration = 2 * time.Minute

func shaWaitDuration() time.Duration {
	if ms := os.Getenv("CIRCLE_SHA_WAIT_MS"); ms != "" {
		if n, err := strconv.Atoi(ms); err == nil {
			return time.Duration(n) * time.Millisecond
		}
	}
	return defaultSHAWaitDuration
}

func newWatchCmd() *cobra.Command {
	var (
		projectSlug string
		branch      string
		sha         string
		tag         string
		timeout     time.Duration
		failFast    bool
		noFail      bool
		all         bool
		rerun       string
	)

	cmd := &cobra.Command{
		Use:   "watch [<run-id>]",
		Short: "Watch a run until it completes",
		Annotations: map[string]string{
			"help:arguments": heredoc.Docf(`
				%[1]s<run-id>%[1]s is optional: a run UUID (as shown by %[1]scircleci run list --json%[1]s)
				or a run number (as shown by %[1]scircleci run list%[1]s).

				When omitted, the latest run for the current branch is watched.
			`, "`"),
		},
		Long: heredoc.Doc(`
			Monitor a CircleCI run and block until it finishes. By default, watch the run
			for the current branch. When running in a TTY, displays a live table of
			workflows and jobs. Completed reruns are grouped by workflow name; use --all
			to display every workflow in the run. When piped or in CI, prints a line on change.

			Exit codes: 0=success, 1=failed, 6=cancelled, 7=config error, 8=timed out.
		`),
		Example: heredoc.Doc(`
			# Watch the latest run on the current branch
			$ circleci run watch

			# Push and watch in one step
			$ git push && circleci run watch --sha $(git rev-parse HEAD)

			# Watch by UUID (e.g. from 'run list --json')
			$ circleci run watch 5034460f-c7c4-4c43-9457-de07e2029e7b

			# Exit as soon as any job fails
			$ circleci run watch --failfast
		`),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			autoRerun := ui.AutoRerunOff
			switch rerun {
			case "", "false":
			case "true":
				autoRerun = ui.AutoRerunOn
			case "once":
				autoRerun = ui.AutoRerunOnce
			default:
				return fmt.Errorf("invalid value %q for --rerun: must be true, false, or once", rerun)
			}
			ctx := cmd.Context()
			client, err := cmdutil.LoadClient(ctx)
			if err != nil {
				return err
			}
			return runWatch(ctx, client, args, projectSlug, branch, sha, tag, timeout, failFast, noFail, all, autoRerun)
		},
	}

	cmd.Flags().StringVar(&projectSlug, "project", "", "Project slug (e.g. gh/org/repo); defaults to git remote")
	cmd.Flags().StringVarP(&branch, "branch", "b", "", "Branch to watch (defaults to current branch)")
	cmd.Flags().StringVar(&sha, "sha", "", "Watch run for this commit SHA; polls up to 2m if not yet created")
	cmd.Flags().StringVar(&tag, "tag", "", "Watch the latest run for this Git tag")
	cmd.Flags().DurationVar(&timeout, "timeout", 30*time.Minute, "Maximum time to wait for run completion")
	cmd.Flags().BoolVar(&failFast, "failfast", false, "Exit as soon as any job fails, without waiting for the rest of the run")
	cmd.Flags().BoolVar(&noFail, "nofail", false, "Keep the interactive watch open after failure to rerun failed jobs")
	cmd.Flags().BoolVar(&all, "all", false, "Show all workflows, including completed reruns")
	cmd.Flags().StringVar(&rerun, "rerun", "", "Automatically rerun failed jobs. Usage: --rerun=[true|false|once]")
	cmd.Flags().Lookup("rerun").NoOptDefVal = "true"

	return cmd
}

func runWatch(ctx context.Context, client *apiclient.Client, args []string, projectSlug, branch, sha, tag string, timeout time.Duration, failFast, noFail, all bool, autoRerun ui.AutoRerunMode) error {
	var (
		id  uuid.UUID
		err error
	)
	isUUID := false
	if len(args) == 1 {
		id, err = uuid.Parse(args[0])
		isUUID = err == nil
	}

	needsGit := !isUUID && (projectSlug == "" || (branch == "" && sha == "" && tag == "" && len(args) == 0))
	if needsGit {
		info, err := gitremote.Detect()
		if err != nil {
			return cmdutil.GitDetectErr(err, "Or specify --project and --branch explicitly")
		}
		if projectSlug == "" {
			projectSlug = info.Slug
		}
		if branch == "" {
			branch = info.Branch
		}
	}

	var r *apiclient.RunV3

	switch {
	case isUUID:
		r, err = client.GetRunV3(ctx, id)
		if err != nil {
			return apiErr(err, args[0])
		}

	case len(args) == 1:
		// Number lookup via V2, then resolve to V3.
		number, _ := strconv.ParseInt(args[0], 10, 64)
		p, pErr := client.GetPipelineByNumber(ctx, projectSlug, number)
		if pErr != nil {
			return apiErr(pErr, fmt.Sprintf("%s #%s", projectSlug, args[0]))
		}
		r, err = client.GetRunV3(ctx, p.ID)
		if err != nil {
			return apiErr(err, p.ID.String())
		}

	case sha != "":
		r, err = waitForRunBySHA(ctx, client, projectSlug, branch, sha)
		if err != nil {
			return err
		}

	case tag != "":
		proj, pErr := client.GetProjectBySlug(ctx, projectSlug)
		if pErr != nil {
			return apiErr(pErr, projectSlug)
		}
		now := time.Now().UTC()
		runs, sErr := client.SearchRunsV3(ctx, apiclient.RunSearchParams{
			ProjectIDs: []string{proj.ID.String()},
			From:       now.AddDate(0, 0, -90),
			To:         now,
			Filter:     fmt.Sprintf("pipeline.git.tag == %q", tag),
			Limit:      1,
		})
		if sErr != nil {
			return apiErr(sErr, fmt.Sprintf("%s tag %s", projectSlug, tag))
		}
		if len(runs) == 0 {
			return apiErr(fmt.Errorf("no runs found"), fmt.Sprintf("%s tag %s", projectSlug, tag))
		}
		r = &runs[0]

	default:
		proj, pErr := client.GetProjectBySlug(ctx, projectSlug)
		if pErr != nil {
			return apiErr(pErr, projectSlug)
		}
		now := time.Now().UTC()
		runs, sErr := client.SearchRunsV3(ctx, apiclient.RunSearchParams{
			ProjectIDs: []string{proj.ID.String()},
			From:       now.AddDate(0, 0, -90),
			To:         now,
			Filter:     apiclient.BuildRunFilter(branch, ""),
			Limit:      1,
		})
		if sErr != nil {
			return apiErr(sErr, fmt.Sprintf("%s@%s", projectSlug, branch))
		}
		if len(runs) == 0 {
			return apiErr(fmt.Errorf("no runs found"), fmt.Sprintf("%s@%s", projectSlug, branch))
		}
		r = &runs[0]
	}

	displayBranch := r.Branch
	if displayBranch == "" {
		displayBranch = branch
	}

	// An interactive terminal gets the live table, which names the run in its own
	// header. Everywhere else — piped, redirected, or CI — the run is announced on
	// one line and progress is reported a line at a time.
	if iostream.IsInteractive(ctx) {
		return watchInteractive(ctx, client, r.ID, displayBranch, timeout, failFast, noFail, all, autoRerun)
	}

	iostream.ErrPrintf(ctx, "Watching run %s (%s)\n\n", r.ID, displayBranch)

	return watchUntilDone(ctx, client, r.ID, timeout, failFast, all)
}

// waitForRunBySHA searches for a run matching the given commit SHA via V3 search,
// polling every 5 seconds for up to shaWaitDuration() if not immediately found.
func waitForRunBySHA(ctx context.Context, client *apiclient.Client, projectSlug, branch, sha string) (*apiclient.RunV3, error) {
	proj, err := client.GetProjectBySlug(ctx, projectSlug)
	if err != nil {
		return nil, apiErr(err, projectSlug)
	}

	waitDur := shaWaitDuration()
	deadline := time.Now().Add(waitDur)
	interval := 5 * time.Second
	printed := false

	filter := fmt.Sprintf("pipeline.git.revision == %q", sha)
	if branch != "" {
		filter += fmt.Sprintf(" and pipeline.git.branch == %q", branch)
	}

	for {
		now := time.Now().UTC()
		runs, searchErr := client.SearchRunsV3(ctx, apiclient.RunSearchParams{
			ProjectIDs: []string{proj.ID.String()},
			From:       now.AddDate(0, 0, -1),
			To:         now,
			Filter:     filter,
			Limit:      1,
		})
		if searchErr != nil {
			if errors.Is(searchErr, context.Canceled) {
				return nil, watchInterrupted()
			}
			return nil, apiErr(searchErr, projectSlug)
		}
		if len(runs) > 0 {
			return &runs[0], nil
		}

		if time.Now().After(deadline) {
			return nil, clierrors.New("run.sha_not_found", "Run not found",
				fmt.Sprintf("No run found for commit %s in %s after %s.", sha, projectSlug, waitDur)).
				WithSuggestions(
					"Verify the push triggered a run in CircleCI",
					"Check the SHA is correct: git rev-parse HEAD",
				).
				WithExitCode(clierrors.ExitNotFound)
		}

		if !printed {
			iostream.ErrPrintf(ctx, "Waiting for run for commit %s...\n", sha)
			printed = true
		}
		if err := sleepOrCancel(ctx, interval); err != nil {
			return nil, watchInterrupted()
		}
	}
}

// watchInteractive runs the watch as a bubbletea program (see
// ui.RunWatchFlowModel): a live table of workflows and jobs on stderr, redrawn
// in place, that ends itself when the run does. The program only collects the
// outcome; the summary line and exit code are decided here, by the same
// functions the non-interactive path uses, so both agree on what a failed run
// looks like.
func watchInteractive(ctx context.Context, client *apiclient.Client, runID uuid.UUID, branch string, timeout time.Duration, failFast, noFail, all bool, autoRerun ui.AutoRerunMode) error {
	appURL, err := cmdutil.AppURL(ctx)
	if failFast && err != nil {
		return err
	}
	model := ui.NewRunWatchFlow(ctx, ui.RunWatchFlowOptions{
		RunID:       runID,
		Branch:      branch,
		Color:       iostream.ColorEnabled(ctx),
		Animate:     iostream.SpinnerEnabled(ctx),
		ClockLayout: iostream.ClockLayout(),
		Theme:       iostream.ResolvedTheme(ctx),
		FailFast:    failFast,
		NoFail:      noFail,
		AutoRerun:   autoRerun,
		Timeout:     timeout,
		Fetch: func(ctx context.Context) (ui.RunWatchState, error) {
			state, err := fetchWatchState(ctx, client, runID)
			if err != nil {
				return ui.RunWatchState{}, err
			}
			state.all = all
			return watchState(state, appURL), nil
		},
		Output: iostream.Out(ctx),
		FetchStepOutput: func(ctx context.Context, jobID uuid.UUID, execution, stepNum int) (string, error) {
			stdout, err := client.GetJobStdout(ctx, jobID, execution, stepNum)
			if err != nil {
				return "", err
			}
			stderr, err := client.GetJobStderr(ctx, jobID, execution, stepNum)
			if err != nil {
				return "", err
			}
			var output bytes.Buffer
			if err := termrender.RenderStyled(&output, bytes.NewReader(append(stdout, stderr...))); err != nil {
				return "", err
			}
			return output.String(), nil
		},
	})

	final, err := tea.NewProgram(model,
		tea.WithContext(ctx),
		tea.WithInput(iostream.In(ctx)),
		tea.WithOutput(iostream.Err(ctx)),
	).Run()
	if err != nil {
		// A SIGINT that arrived as a signal rather than a keystroke, or a
		// cancelled context, ends the program with one of bubbletea's terminal
		// errors. That is the user stopping the watch, not the watch failing.
		if errors.Is(err, tea.ErrInterrupted) || errors.Is(err, tea.ErrProgramKilled) ||
			errors.Is(err, context.Canceled) {
			return watchInterrupted()
		}
		return clierrors.New("run.watch_display_failed", "Failed to display the run",
			err.Error()).WithExitCode(clierrors.ExitGeneralError)
	}

	finalModel := final.(ui.RunWatchFlowModel)
	res := finalModel.Result()

	// The interactive view is deliberately bounded to the terminal height. Print
	// the header and table as stable output after Bubble Tea clears that view, so
	// completed runs retain every row without scrolling the header away.
	iostream.Printf(ctx, "%s\n\n", finalModel.ViewHeader())
	iostream.Printf(ctx, "%s\n", strings.Join(finalModel.ViewTable(), "\n"))
	iostream.ErrPrintf(ctx, "\n")
	if res.RerunWfID != uuid.Nil {
		newID, err := client.RerunWorkflow(ctx, res.RerunWfID.String(), apiclient.RerunOptions{FromFailed: true})
		if err != nil {
			return apiErr(err, res.RerunWfID.String())
		}
		iostream.ErrPrintf(ctx, "Rerunning failed jobs from %s as workflow %s\n", res.RerunWfID, newID)
		newWorkflowID, err := uuid.Parse(newID)
		if err != nil {
			return clierrors.New("run.watch_invalid_workflow_id", "Invalid workflow ID from rerun", err.Error()).
				WithExitCode(clierrors.ExitAPIError)
		}
		if err := waitForWorkflowInRun(ctx, client, runID, newWorkflowID, timeout); err != nil {
			return err
		}
		nextAutoRerunMode := res.AutoRerun
		if nextAutoRerunMode == ui.AutoRerunOnce {
			nextAutoRerunMode = ui.AutoRerunOff
		}
		return watchInteractive(ctx, client, runID, branch, timeout, failFast, noFail, all, nextAutoRerunMode)
	}

	switch {
	case res.Cancelled:
		if res.State.Done {
			return watchFinalResult(ctx, res.State, runID, res.Elapsed)
		}
		return watchInterrupted()
	case res.Err != nil:
		return clierrors.New("api.error", "API error while watching run", res.Err.Error()).
			WithExitCode(clierrors.ExitAPIError)
	case res.TimedOut:
		return watchTimedOut(runID, timeout)
	case res.FailFast:
		return watchFailFastResult(ctx, res.State, runID, res.Elapsed)
	default:
		return watchFinalResult(ctx, res.State, runID, res.Elapsed)
	}
}

func waitForWorkflowInRun(ctx context.Context, client *apiclient.Client, runID, workflowID uuid.UUID, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		workflows, err := client.GetRunWorkflowsV3(ctx, runID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return watchInterrupted()
			}
			return clierrors.New("api.error", "API error while watching run", err.Error()).
				WithExitCode(clierrors.ExitAPIError)
		}
		for _, workflow := range workflows {
			if workflow.ID == workflowID {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return watchTimedOut(runID, timeout)
		}
		if err := sleepOrCancel(ctx, ui.RunWatchPollInterval); err != nil {
			return watchInterrupted()
		}
	}
}

// watchUntilDone polls the given run until all workflows reach a terminal state
// or the timeout elapses, printing one line per observed change. This is the
// non-interactive path: no cursor movement, so the output survives being piped
// to a file or a CI log.
func watchUntilDone(ctx context.Context, client *apiclient.Client, runID uuid.UUID, timeout time.Duration, failFast, showAll bool) error {
	deadline := time.Now().Add(timeout)
	start := time.Now()

	var prevFingerprint string
	notedPending := false
	pollInterval := ui.RunWatchPollInterval
	watchStarted := time.Now()

	for {
		raw, err := fetchWatchState(ctx, client, runID)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return watchInterrupted()
			}
			return clierrors.New("api.error", "API error while watching run", err.Error()).
				WithExitCode(clierrors.ExitAPIError)
		}

		raw.all = showAll
		state := watchState(raw, "")
		elapsed := time.Since(start)

		if fingerprint := watchFingerprint(state); fingerprint != prevFingerprint {
			printWatchLine(ctx, state, elapsed)
			prevFingerprint = fingerprint
		}

		// A dynamic-config run goes quiet here: its setup workflow has ended and the
		// continued workflow does not exist yet, so nothing further prints until one
		// appears — or, if the continued config is rejected, until the run ends
		// carrying the error. Say so once, so the wait does not read as a hung watch.
		if !state.Done && state.AllWorkflowsEnded && !notedPending {
			iostream.ErrPrintf(ctx, "All workflows have ended; waiting for the run itself to finish.\n")
			notedPending = true
		}

		switch {
		case state.Done:
			return watchFinalResult(ctx, state, runID, elapsed)
		case failFast && len(state.FailedJobs()) > 0:
			return watchFailFastResult(ctx, state, runID, elapsed)
		case time.Now().After(deadline):
			return watchTimedOut(runID, timeout)
		}

		if err := sleepOrCancel(ctx, pollInterval); err != nil {
			return watchInterrupted()
		}
		if time.Since(watchStarted) >= ui.RunWatchBackoffDelay && pollInterval < ui.RunWatchMaxPollInterval {
			pollInterval = min(pollInterval+ui.RunWatchPollBackoff, ui.RunWatchMaxPollInterval)
		}
	}
}

// watchState adapts one poll of run state to the rows the watch table draws,
// plus the two questions both watch paths ask of it: is the run over, and how
// did it end. The status glyph and word come from the single-width
// PhaseOutcomeSymbol/PhaseOutcomeText pair rather than PhaseOutcomeStatus, whose
// emoji shortcodes only render when passed through markdown.
//
// appURL is the CircleCI app host the rows link to, or "" to leave them
// unlinked; the flow only draws links when color is on, so a caller that could
// not resolve the host — or one running without a terminal — simply gets plain
// names.
func watchState(state runGetOutput, appURL string) ui.RunWatchState {
	out := ui.RunWatchState{
		Workflows:         make([]ui.RunWatchWorkflow, 0, len(state.Workflows)),
		JobDetails:        make([]apiclient.JobV3, 0),
		Errors:            watchErrors(state.Errors),
		Warnings:          watchWarnings(state.Warnings),
		Done:              runEnded(state),
		AllWorkflowsEnded: allWorkflowsEnded(state.Workflows),
		Outcome:           deriveDisplayStatus(state),
	}
	for _, wf := range state.Workflows {
		row := ui.RunWatchWorkflow{
			ID:        wf.ID,
			Name:      wf.Name,
			Symbol:    apiclient.PhaseOutcomeSymbol(wf.Phase, wf.Outcome, wf.CurrentOutcome),
			Status:    apiclient.PhaseOutcomeText(wf.Phase, wf.Outcome, wf.CurrentOutcome),
			CreatedAt: wf.createdAt,
			EndedAt:   wf.endedAt,
			Jobs:      make([]ui.RunWatchJob, 0, len(wf.Jobs)),
		}
		if appURL != "" {
			row.URL = cmdutil.WatchWorkflowURL(appURL, state.projectSlug, state.pipelineNumber, wf.ID)
		}
		nameLen := firstLineLen(wf.Name)
		if nameLen > out.MaxWorkflowNameLength {
			out.MaxWorkflowNameLength = nameLen
		}
		for _, j := range wf.Jobs {
			if j.detail != nil {
				out.JobDetails = append(out.JobDetails, *j.detail)
			}
			job := ui.RunWatchJob{
				ID:        j.ID,
				Name:      j.Name,
				Symbol:    apiclient.PhaseOutcomeSymbol(j.Phase, j.Outcome, j.CurrentOutcome),
				Status:    apiclient.PhaseOutcomeText(j.Phase, j.Outcome, j.CurrentOutcome),
				Type:      j.Type,
				StartedAt: j.startedAt,
				EndedAt:   j.endedAt,
				Failed:    j.failed(),
				RunsDone:  j.runsDone,
				RunsTotal: j.runsTotal,
				Steps:     make([]ui.RunWatchStep, 0, len(j.steps)),
			}
			nameLen := firstLineLen(job.Name)
			if nameLen > out.MaxJobNameLength {
				out.MaxJobNameLength = nameLen
			}
			for _, step := range j.steps {
				stepRow := step
				if appURL != "" {
					stepRow.URL = cmdutil.StepURL(appURL, state.projectSlug, state.pipelineNumber, wf.ID, j.JobNumber, step.Execution, step.StepNum)
				}
				job.Steps = append(job.Steps, stepRow)
				nameLen := firstLineLen(step.Name)
				if nameLen > out.MaxStepNameLength {
					out.MaxStepNameLength = nameLen
				}
			}
			if appURL != "" {
				job.URL = cmdutil.JobNumberURL(appURL, state.projectSlug, state.pipelineNumber, wf.ID, j.JobNumber)
			}
			row.Jobs = append(row.Jobs, job)
		}
		out.Workflows = append(out.Workflows, row)
	}
	if !state.all {
		out.Workflows = latestWatchWorkflows(out.Workflows)
	} else {
		slices.Reverse(out.Workflows)
	}
	return out
}

// firstLineLen returns the byte length used for sizing a name column,
// stopping at the first line break.
func firstLineLen(name string) int {
	if i := strings.IndexAny(name, "\r\n"); i >= 0 {
		return i
	}
	return len(name)
}

func latestWatchWorkflows(workflows []ui.RunWatchWorkflow) []ui.RunWatchWorkflow {
	latest := make(map[string]int, len(workflows))
	for i, wf := range workflows {
		if previous, ok := latest[wf.Name]; !ok || wf.CreatedAt.After(workflows[previous].CreatedAt) {
			latest[wf.Name] = i
		}
	}
	filtered := make([]ui.RunWatchWorkflow, 0, len(workflows))
	for i, wf := range workflows {
		if wf.EndedAt == nil || latest[wf.Name] == i {
			filtered = append(filtered, wf)
		}
	}
	return filtered
}

func sleepOrCancel(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func watchInterrupted() *clierrors.CLIError {
	return clierrors.New("run.interrupted", "Watch interrupted",
		"Stopped watching before the run completed. The run is still active in CircleCI.").
		WithExitCode(clierrors.ExitCancelled)
}

func watchTimedOut(runID uuid.UUID, timeout time.Duration) *clierrors.CLIError {
	return clierrors.New("run.timeout", "Watch timed out",
		fmt.Sprintf("Run %s did not complete within %s.", runID, timeout)).
		WithExitCode(clierrors.ExitTimeout)
}

// fetchWatchState retrieves the current run state including all workflows
// and their jobs, reusing buildOutput from get.go.
func fetchWatchState(ctx context.Context, client *apiclient.Client, runID uuid.UUID) (runGetOutput, error) {
	r, err := client.GetRunV3(ctx, runID)
	if err != nil {
		return runGetOutput{}, err
	}
	pipeline, err := client.GetPipeline(ctx, runID.String())
	if err != nil {
		return runGetOutput{}, err
	}
	workflows, err := client.GetRunWorkflowsV3(ctx, runID)
	if err != nil {
		return runGetOutput{}, err
	}
	wfJobs := make([][]apiclient.WorkflowJobV3, len(workflows))
	for i, wf := range workflows {
		jobs, err := client.GetWorkflowJobsV3(ctx, wf.ID)
		if err != nil {
			return runGetOutput{}, err
		}
		wfJobs[i] = jobs
	}
	out := buildOutput(r, workflows, wfJobs)
	out.projectSlug = pipeline.ProjectSlug
	out.pipelineNumber = pipeline.Number
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(maxWorkflowFetches)
	for i := range out.Workflows {
		for j := range out.Workflows[i].Jobs {
			job := &out.Workflows[i].Jobs[j]
			if apiclient.PhaseNotStarted(job.Phase) {
				continue
			}
			if job.Phase == apiclient.PhaseEnded && job.Outcome != "failed" {
				if job.runsTotal == 0 {
					job.runsTotal = 1
				}
				job.runsDone = job.runsTotal
				continue
			}
			g.Go(func() error {
				detail, err := client.GetJobV3(ctx, job.ID)
				if err != nil {
					// Execution counts are supplementary; an unavailable detail
					// endpoint must not stop the run watch.
					return nil
				}
				job.detail = detail
				job.runsTotal = len(detail.Executions)
				for _, execution := range detail.Executions {
					var runningStep, lastNamedStep *apiclient.JobV3Step
					hasFailedStep := false
					for i := range execution.Steps {
						step := &execution.Steps[i]
						if ui.IsFailedStepStatus(step.Outcome) {
							job.steps = appendWatchStep(job.steps, execution.Index, step, true)
							hasFailedStep = true
						}
						if step.Name != "" {
							lastNamedStep = step
						}
						if step.Phase == apiclient.PhaseStarted && step.StoppedAt == nil {
							runningStep = step
						}
					}
					done := len(execution.Steps) > 0 && execution.Steps[len(execution.Steps)-1].StoppedAt != nil
					if runningStep != nil {
						job.steps = appendWatchStep(job.steps, execution.Index, runningStep, done)
					} else if lastNamedStep != nil && !hasFailedStep {
						job.steps = appendWatchStep(job.steps, execution.Index, lastNamedStep, done)
					}
					if done {
						job.runsDone++
					}
				}
				return nil
			})
		}
	}
	if err := g.Wait(); err != nil {
		return runGetOutput{}, err
	}
	return out, nil
}

func appendWatchStep(steps []ui.RunWatchStep, execution int, step *apiclient.JobV3Step, done bool) []ui.RunWatchStep {
	var startedAt *time.Time
	if !step.StartedAt.IsZero() {
		startedAt = &step.StartedAt
	}
	return append(steps, ui.RunWatchStep{
		Execution: execution,
		Done:      done,
		StepNum:   step.Num,
		Name:      step.Name,
		Command:   step.Command,
		Symbol:    apiclient.PhaseOutcomeSymbol(step.Phase, step.Outcome, ""),
		Status:    apiclient.PhaseOutcomeText(step.Phase, step.Outcome, ""),
		StartedAt: startedAt,
		EndedAt:   step.StoppedAt,
	})
}

// runEnded reports whether the run itself has finished, and is the only thing
// the watch treats as the run being over. Its workflows are not: a dynamic-config
// run whose setup workflow has ended is still going — the continued workflow does
// not exist yet, and if its config is rejected it never will — so a watch that
// stopped at "every workflow has ended" would report the setup workflow's success
// as the run's, and never mention the continuation being rejected. A run that
// failed before producing any workflow has none to read either way.
func runEnded(r runGetOutput) bool {
	return r.Phase == apiclient.PhaseEnded
}

// allWorkflowsEnded reports that the run has produced at least one workflow and
// every one of them has ended. That is not the run being over (see runEnded); it
// is what the watch says so on screen for, since the table stops changing there
// while the run carries on.
func allWorkflowsEnded(workflows []workflowOutput) bool {
	if len(workflows) == 0 {
		return false
	}
	for _, wf := range workflows {
		if wf.Phase != apiclient.PhaseEnded {
			return false
		}
	}
	return true
}

// watchErrors adapts a run's own errors — a config that would not compile, a
// continuation that was rejected — to the watch state's error type.
func watchErrors(errs []errorOutput) []ui.RunWatchError {
	out := make([]ui.RunWatchError, 0, len(errs))
	for _, e := range errs {
		out = append(out, ui.RunWatchError{Type: e.Type, Message: e.Message})
	}
	return out
}

func watchWarnings(warns []warningOutput) []ui.RunWatchWarning {
	out := make([]ui.RunWatchWarning, 0, len(warns))
	for _, w := range warns {
		out = append(out, ui.RunWatchWarning{Type: w.Type, Message: w.Message, Description: w.Description, URL: w.URL})
	}
	return out
}

// watchFingerprint summarises the statuses in a poll, so the non-interactive
// path can print a line only when something actually moved.
func watchFingerprint(state ui.RunWatchState) string {
	var b strings.Builder
	for _, wf := range state.Workflows {
		b.WriteString(wf.Name)
		b.WriteByte('=')
		b.WriteString(wf.Status)
		b.WriteByte(';')
		for _, j := range wf.Jobs {
			b.WriteString(j.Name)
			b.WriteByte('=')
			b.WriteString(j.Status)
			b.WriteByte(';')
			for _, step := range j.Steps {
				b.WriteString(fmt.Sprintf("%d:%s:%s;", step.Execution, step.Symbol, step.Name))
			}
		}
	}
	return b.String()
}

func printWatchLine(ctx context.Context, state ui.RunWatchState, elapsed time.Duration) {
	parts := make([]string, 0, len(state.Workflows))
	for _, wf := range state.Workflows {
		parts = append(parts, fmt.Sprintf("%s=%s", wf.Name, wf.Status))
		for _, job := range wf.Jobs {
			for _, step := range job.Steps {
				label := step.Name
				if job.RunsTotal > 1 {
					label = fmt.Sprintf("%d: %s", step.Execution, label)
				}
				parts = append(parts, fmt.Sprintf("%s step=%s %s", job.Name, step.Symbol, label))
			}
		}
	}
	iostream.ErrPrintf(ctx, "[%s]  %s\n", ui.FormatElapsed(elapsed), strings.Join(parts, "  "))
}

func watchFailFastResult(ctx context.Context, state ui.RunWatchState, runID uuid.UUID, elapsed time.Duration) error {
	printWatchWarnings(ctx, state)
	names := failedJobNames(state)
	iostream.ErrPrintf(ctx, "%s Run %s has failing job(s): %s — exiting (%s)\n",
		iostream.SymbolFail(ctx), runID, strings.Join(names, ", "), ui.FormatElapsed(elapsed))
	return clierrors.New("run.failed", "Run failed",
		fmt.Sprintf("Run %s has %d failing job(s); exiting due to --failfast.", runID, len(names))).
		// No rerun suggestion: the workflow may still be running.
		WithSuggestions(fixSuggestions(state, runID)...).
		WithExitCode(clierrors.ExitGeneralError)
}

func failedJobNames(state ui.RunWatchState) []string {
	failed := state.FailedJobs()
	names := make([]string, 0, len(failed))
	for _, j := range failed {
		names = append(names, j.Name)
	}
	return names
}

func watchFinalResult(ctx context.Context, state ui.RunWatchState, runID uuid.UUID, elapsed time.Duration) error {
	printWatchWarnings(ctx, state)
	switch state.Outcome {
	case "succeeded":
		iostream.ErrPrintf(ctx, "%s Run %s succeeded (%s)\n",
			iostream.SymbolOK(ctx), runID, ui.FormatElapsed(elapsed))
		return nil
	case "canceled":
		iostream.ErrPrintf(ctx, "Run %s was cancelled (%s)\n", runID, ui.FormatElapsed(elapsed))
		return clierrors.New("run.cancelled", "Run cancelled",
			fmt.Sprintf("Run %s was cancelled.", runID)).
			WithExitCode(clierrors.ExitCancelled)
	default:
		iostream.ErrPrintf(ctx, "%s Run %s failed (%s)\n",
			iostream.SymbolFail(ctx), runID, ui.FormatElapsed(elapsed))
		return clierrors.New("run.failed", "Run failed", runFailureMessage(runID, state)).
			WithSuggestions(runFailureSuggestions(state, runID)...).
			WithExitCode(runFailureExitCode(state))
	}
}

// runFailureMessage explains a finished run that did not succeed. A run's own
// errors carry the explanation when it has any: they are the failures that belong
// to the run rather than to one of its jobs, and the case that arrives here with
// nothing else to show is a dynamic-config run whose continued config was
// rejected — its setup workflow succeeded, no job failed, and the API reports the
// run itself as succeeded, so the error it carries is the only account of what
// went wrong.
func runFailureMessage(runID uuid.UUID, state ui.RunWatchState) string {
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "Run %s failed.", runID)
	for _, e := range state.Errors {
		_, _ = fmt.Fprintf(&b, "\n\n%s", runErrorLine(e))
	}
	return b.String()
}

// runErrorLine renders one run error as "<type> error: <message>", or as the
// message alone when the API gave the error no type.
func runErrorLine(e ui.RunWatchError) string {
	msg := strings.TrimSpace(e.Message)
	if e.Type == "" {
		return "error: " + msg
	}
	return e.Type + " error: " + msg
}

func printWatchWarnings(ctx context.Context, state ui.RunWatchState) {
	for _, w := range state.Warnings {
		iostream.ErrPrintf(ctx, "%s %s\n", iostream.SymbolWarn(ctx), strings.TrimSpace(w.Message))
		if w.Description != "" {
			iostream.ErrPrintf(ctx, "  %s\n", w.Description)
		}
		if w.URL != "" {
			iostream.ErrPrintf(ctx, "  \u2192 %s\n", w.URL)
		}
	}
}

// runFailureSuggestions is what to do next about a failed run. For a config
// error in a dynamic-config run, the config to validate is the one the setup
// workflow generated, not the one in the repository.
func runFailureSuggestions(state ui.RunWatchState, runID uuid.UUID) []string {
	var suggestions []string
	if hasConfigError(state) {
		suggestions = append(suggestions,
			"Validate the config locally: circleci config validate .circleci/config.yml",
			"For dynamic config, validate the config the setup job generates, not .circleci/config.yml",
		)
	}
	suggestions = append(suggestions, fixSuggestions(state, runID)...)
	return append(suggestions, rerunSuggestions(state, runID)...)
}

// fixSuggestions is what to run to fix a failed run: read its failed output,
// then push a fix and watch the run it triggers.
func fixSuggestions(state ui.RunWatchState, runID uuid.UUID) []string {
	suggestions := []string{
		fmt.Sprintf("Read the failed steps' output: circleci run get %s --failure-report", runID),
	}
	suggestions = append(suggestions, failedJobLogSuggestions(state, runID)...)
	return append(suggestions, "To push a fix and watch the new run: "+pushAndWatchCommand)
}

// runFailureExitCode separates a run the platform would not accept from one that
// ran and failed. A config error means nothing was wrong with the run's jobs —
// there was no valid config to build them from — so it exits like the other
// validation failures in the CLI rather than as a general error.
func runFailureExitCode(state ui.RunWatchState) int {
	if hasConfigError(state) && len(state.FailedJobs()) == 0 {
		return clierrors.ExitValidationFail
	}
	return clierrors.ExitGeneralError
}

// hasConfigError reports whether any of the run's own errors is a config error —
// the type the API attaches to a config it would not compile, including the
// continued config of a dynamic-config run.
func hasConfigError(state ui.RunWatchState) bool {
	for _, e := range state.Errors {
		if e.Type == "config" {
			return true
		}
	}
	return false
}

// failedJobLogSuggestions builds one runnable suggestion per failed job, up to
// maxListedFailures in API order, and counts the rest. The job UUID is already
// in the state we just rendered, so it is interpolated into the command rather
// than left as a placeholder the user has to resolve. A job that arrived
// without an ID falls back to the placeholder — a nil UUID would produce a
// command that looks copy-pasteable but cannot work.
func failedJobLogSuggestions(state ui.RunWatchState, runID uuid.UUID) []string {
	return cappedLines(state.FailedJobs(), "failed job", "failed jobs", runID, func(j ui.RunWatchJob) string {
		id := "<job-id>"
		if j.ID != uuid.Nil {
			id = j.ID.String()
		}
		return fmt.Sprintf("Full output for failed job %q: circleci job output list %s", j.Name, id)
	})
}

// rerunSuggestions offers a rerun of the failed jobs of each workflow that has
// any, up to maxListedFailures in API order, and counts the rest. It is one
// line per workflow because workflow rerun takes a single ID.
func rerunSuggestions(state ui.RunWatchState, runID uuid.UUID) []string {
	return cappedLines(state.FailedWorkflows(), "failed workflow", "failed workflows", runID, func(wf ui.RunWatchWorkflow) string {
		return fmt.Sprintf(
			"If %q failed transiently (network timeout, lost executor), rerun its failed jobs: %s",
			wf.Name, rerunFromFailedCommand(wf.ID))
	})
}
