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

package ui

import (
	"fmt"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"github.com/CircleCI-Public/circleci-cli/clikit/ui/components"
	"github.com/CircleCI-Public/circleci-cli/clikit/ui/theme"
	"github.com/CircleCI-Public/circleci-cli/internal/apiclient"
	"github.com/google/uuid"
)

// FailedStepOption carries the step details needed to label a menu item and
// fetch its output. Callers adapt their own run or job data into this type.
type FailedStepOption struct {
	JobID     uuid.UUID
	JobName   string
	Execution int
	StepNum   int
	StepName  string
	Parallel  bool
}

// FailedSteps converts raw job API responses into options for the
// failed-step picker, retaining only steps with a failed status.
func FailedSteps(jobs []apiclient.JobV3) []FailedStepOption {
	var failed []FailedStepOption
	for _, job := range jobs {
		parallel := len(job.Executions) > 1
		for _, execution := range job.Executions {
			for _, step := range execution.Steps {
				if IsFailedStepStatus(step.Outcome) {
					failed = append(failed, FailedStepOption{
						JobID: job.ID, JobName: job.Name, Execution: execution.Index,
						StepNum: step.Num, StepName: step.Name, Parallel: parallel,
					})
				}
			}
		}
	}
	return failed
}

// FailedStepMenu is the shared picker used by run watch and job output get.
// Enter selects a step; escape, q, or ctrl+c dismisses the picker.
type FailedStepMenu struct {
	menu      components.SelectModel
	steps     []FailedStepOption
	selected  int
	dismissed bool
}

func NewFailedStepMenu(steps []FailedStepOption, height int, palette theme.Palette) FailedStepMenu {
	labels := make([]string, len(steps))
	icons := make([]string, len(steps))
	for i, step := range steps {
		labels[i] = fmt.Sprintf("%s — %s (#%d)", step.JobName, step.StepName, step.StepNum)
		if step.Parallel {
			labels[i] = fmt.Sprintf("%s — %s (#%d, execution %d)", step.JobName, step.StepName, step.StepNum, step.Execution)
		}
		icons[i] = palette.StatusText("✗", "✗")
	}
	return FailedStepMenu{
		menu:  components.NewSelectModel("Select a failed step", labels).WithIcons(icons).WithHeight(height),
		steps: append([]FailedStepOption(nil), steps...),
	}
}

// IsFailedStepStatus reports whether a terminal step status represents a
// failure, including failures reported as timeouts or infrastructure errors.
func IsFailedStepStatus(status string) bool {
	switch status {
	case "failed", "timedout", "errored", "infrastructure_fail":
		return true
	default:
		return false
	}
}

func (m FailedStepMenu) Init() tea.Cmd  { return m.menu.Init() }
func (m FailedStepMenu) View() tea.View { return m.menu.View() }
func (m FailedStepMenu) Selected() FailedStepOption {
	if !m.menu.Done() || m.selected < 0 || m.selected >= len(m.steps) {
		return FailedStepOption{}
	}
	return m.steps[m.selected]
}
func (m FailedStepMenu) Done() bool      { return m.menu.Done() }
func (m FailedStepMenu) Dismissed() bool { return m.dismissed }

func (m FailedStepMenu) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if keyMsg, ok := msg.(tea.KeyPressMsg); ok {
		if key.Matches(keyMsg, components.KeyEsc, components.BindQuit, components.KeyCtrlC) {
			m.dismissed = true
			return m, tea.Quit
		}
	}
	updated, cmd := m.menu.Update(msg)
	m.menu = updated.(components.SelectModel)
	if m.menu.Done() {
		m.selected = m.menu.Selected()
		return m, tea.Quit
	}
	return m, cmd
}
