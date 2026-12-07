package taskedit

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nagylzs/gitlab-kanboard-gateway/internal/kanboard"
	"github.com/nagylzs/gitlab-kanboard-gateway/internal/taskdump"
)

// SubtaskResult is the subtask after the change (or before, when it was removed).
type SubtaskResult struct {
	TaskId int `json:"task_id"`
	taskdump.Subtask
}

// SubtaskInput describes a new subtask, or the change of one. Empty strings and nil
// numbers are left unchanged (for a new subtask: no assignee, todo, no hours).
type SubtaskInput struct {
	Title          string
	Assignee       string // "me", user id, name or username of a project member; "nobody" clears it
	Status         string // todo, in_progress (or "in progress"), done
	EstimatedHours *float64
	SpentHours     *float64
}

// subtaskStatusId turns a status name into Kanboard's number.
func subtaskStatusId(s string) (int, error) {
	switch strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(s, "_", " ")), " ")) {
	case "todo", "to do":
		return 0, nil
	case "in progress":
		return 1, nil
	case "done":
		return 2, nil
	}
	return 0, fmt.Errorf("unknown subtask status %q: use todo, in_progress or done", s)
}

func checkHours(name string, v *float64) error {
	if v != nil && *v < 0 {
		return fmt.Errorf("%v cannot be negative", name)
	}
	return nil
}

// assignee resolves the assignee of a subtask; "nobody" (or "none") is 0.
func (e *Editor) subtaskAssignee(projectId int, ref string) (int, error) {
	switch strings.ToLower(strings.TrimSpace(ref)) {
	case "nobody", "none":
		return 0, nil
	}
	m, err := e.member(projectId, ref)
	if err != nil {
		return 0, err
	}
	return m.id, nil
}

// CreateSubtask adds a subtask to the end of the task's subtask list.
func (e *Editor) CreateSubtask(taskRef string, in SubtaskInput) (*SubtaskResult, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, errors.New("the subtask needs a title")
	}
	if err := errors.Join(checkHours("estimated_hours", in.EstimatedHours), checkHours("spent_hours", in.SpentHours)); err != nil {
		return nil, err
	}
	p := kanboard.KbCreateSubtaskParams{Title: title}
	if in.Status != "" {
		s, err := subtaskStatusId(in.Status)
		if err != nil {
			return nil, err
		}
		p.Status = s
	}
	if in.EstimatedHours != nil {
		p.TimeEstimated = *in.EstimatedHours
	}
	if in.SpentHours != nil {
		p.TimeSpent = *in.SpentHours
	}
	t, err := e.task(taskRef)
	if err != nil {
		return nil, err
	}
	p.TaskId = t.Id
	if in.Assignee != "" {
		if p.UserId, err = e.subtaskAssignee(t.ProjectId, in.Assignee); err != nil {
			return nil, err
		}
	}
	id, err := kanboard.CreateSubtask(e.cfg, p)
	if err != nil {
		return nil, fmt.Errorf("createSubtask: %w", err)
	}
	return e.subtaskResult(t.Id, id)
}

// UpdateSubtask changes the given fields of a subtask of the task.
func (e *Editor) UpdateSubtask(taskRef string, subtaskId int, in SubtaskInput) (*SubtaskResult, error) {
	if in.Title == "" && in.Assignee == "" && in.Status == "" && in.EstimatedHours == nil && in.SpentHours == nil {
		return nil, errors.New("give at least one of title, assignee, status, estimated_hours, spent_hours")
	}
	if err := errors.Join(checkHours("estimated_hours", in.EstimatedHours), checkHours("spent_hours", in.SpentHours)); err != nil {
		return nil, err
	}
	p := kanboard.KbUpdateSubtaskParams{Id: subtaskId, TimeEstimated: in.EstimatedHours, TimeSpent: in.SpentHours}
	if in.Title != "" {
		title := strings.TrimSpace(in.Title)
		if title == "" {
			return nil, errors.New("the subtask title cannot be blank")
		}
		p.Title = &title
	}
	if in.Status != "" {
		s, err := subtaskStatusId(in.Status)
		if err != nil {
			return nil, err
		}
		p.Status = &s
	}
	t, err := e.task(taskRef)
	if err != nil {
		return nil, err
	}
	p.TaskId = t.Id
	if _, err := e.findSubtask(t.Id, subtaskId); err != nil {
		return nil, err
	}
	if in.Assignee != "" {
		u, err := e.subtaskAssignee(t.ProjectId, in.Assignee)
		if err != nil {
			return nil, err
		}
		p.UserId = &u
	}
	if err := kanboard.UpdateSubtask(e.cfg, p); err != nil {
		return nil, fmt.Errorf("updateSubtask %v: %w", subtaskId, err)
	}
	return e.subtaskResult(t.Id, subtaskId)
}

// RemoveSubtask removes a subtask of the task. The subtask must belong to the task, so
// a wrong id cannot remove a subtask of some other task.
func (e *Editor) RemoveSubtask(taskRef string, subtaskId int) (*SubtaskResult, error) {
	t, err := e.task(taskRef)
	if err != nil {
		return nil, err
	}
	st, err := e.findSubtask(t.Id, subtaskId)
	if err != nil {
		return nil, err
	}
	if err := kanboard.RemoveSubtask(e.cfg, subtaskId); err != nil {
		return nil, fmt.Errorf("removeSubtask %v: %w", subtaskId, err)
	}
	return &SubtaskResult{TaskId: t.Id, Subtask: taskdump.SubtaskFrom(*st)}, nil
}

func (e *Editor) findSubtask(taskId, subtaskId int) (*kanboard.KbResponseSubtask, error) {
	subtasks, err := kanboard.GetAllSubtasks(e.cfg, taskId)
	if err != nil {
		return nil, fmt.Errorf("getAllSubtasks: %w", err)
	}
	for i := range subtasks {
		if subtasks[i].Id == subtaskId {
			return &subtasks[i], nil
		}
	}
	return nil, fmt.Errorf("task %v has no subtask %v; the subtask ids are in get_task's subtasks", taskId, subtaskId)
}

func (e *Editor) subtaskResult(taskId, subtaskId int) (*SubtaskResult, error) {
	st, err := e.findSubtask(taskId, subtaskId)
	if err != nil {
		return nil, fmt.Errorf("subtask %v was saved, but could not be read back: %w", subtaskId, err)
	}
	return &SubtaskResult{TaskId: taskId, Subtask: taskdump.SubtaskFrom(*st)}, nil
}
