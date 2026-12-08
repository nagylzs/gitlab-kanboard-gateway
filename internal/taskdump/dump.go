package taskdump

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/nagylzs/gitlab-kanboard-gateway/internal/config"
	"github.com/nagylzs/gitlab-kanboard-gateway/internal/kanboard"
)

type Options struct {
	// Directory to download attachments into (files land in <dir>/<taskId>/).
	// Empty means: do not download, only list attachment metadata.
	DownloadDir string
	// Attachments larger than this are not downloaded (0 = no limit).
	MaxDownloadBytes int64
	// Top-level fields to collect (names from TaskFields); empty means all. The API
	// calls behind the other fields are skipped; SelectFields drops them from the output.
	Fields []string
	// Keep only the newest MaxComments comments (0 = all); comments_omitted counts the rest.
	MaxComments int
}

// Dumper caches lookups (users, projects, columns, ...) across multiple tasks. Its
// methods are safe for concurrent use; DumpMany dumps several tasks at once.
type Dumper struct {
	cfg  config.KanboardConfig
	opts Options

	projects   lookup[kanboard.KbResponseProject]
	columns    lookup[kanboard.KbResponseColumn]
	swimlanes  lookup[kanboard.KbResponseSwimlane]
	categories lookup[kanboard.KbResponseCategory]

	// mu guards the fields below.
	mu    sync.Mutex
	users map[int]*UserRef
	// getUser is admin-only. Once it was refused, users are looked up among the
	// members of the task's project instead (cached per project).
	getUserForbidden bool
	projectUsers     map[int]projectUsers
	// Group_assign plugin: group names (getGroup is admin-only too), and whether
	// the server lacks getTaskGroupAssign (plugin older than 1.8.4).
	groups              map[int]*NamedRef
	getGroupForbidden   bool
	noTaskGroupAssignFn bool
}

type projectUsers struct {
	names map[int]string
	err   error
}

func NewDumper(cfg config.KanboardConfig, opts Options) *Dumper {
	return &Dumper{cfg: cfg, opts: opts, users: make(map[int]*UserRef), projectUsers: make(map[int]projectUsers),
		groups: make(map[int]*NamedRef)}
}

// lookup caches one Kanboard object per id. Concurrent callers asking for the same
// id wait for a single fetch; its error is cached too, for the Dumper's lifetime.
type lookup[T any] struct {
	mu sync.Mutex
	m  map[int]*lookupEntry[T]
}

type lookupEntry[T any] struct {
	once sync.Once
	v    *T
	err  error
}

func (l *lookup[T]) get(id int, fetch func() (*T, error)) (*T, error) {
	l.mu.Lock()
	if l.m == nil {
		l.m = make(map[int]*lookupEntry[T])
	}
	e, ok := l.m[id]
	if !ok {
		e = &lookupEntry[T]{}
		l.m[id] = e
	}
	l.mu.Unlock()
	e.once.Do(func() { e.v, e.err = fetch() })
	return e.v, e.err
}

// DumpResult is the outcome of one task of DumpMany: Doc, or Err as returned by Dump.
type DumpResult struct {
	Doc *TaskDocument
	Err error
}

// DumpMany dumps the tasks with at most workers of them fetched at the same time
// (the calls of one task still run one after another). The results are in the
// order of ids; an id given more than once is fetched once.
func (d *Dumper) DumpMany(ids []int, workers int) []DumpResult {
	byId := make(map[int]*DumpResult, len(ids))
	var (
		wg  sync.WaitGroup
		sem = make(chan struct{}, max(workers, 1))
	)
	for _, id := range ids {
		if _, ok := byId[id]; ok {
			continue
		}
		r := &DumpResult{}
		byId[id] = r
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			r.Doc, r.Err = d.Dump(id)
		}()
	}
	wg.Wait()
	res := make([]DumpResult, len(ids))
	for i, id := range ids {
		res[i] = *byId[id]
	}
	return res
}

// ErrNotFound is returned by Dump when the task id does not exist.
type ErrNotFound struct{ TaskId int }

func (e ErrNotFound) Error() string { return fmt.Sprintf("task %v not found", e.TaskId) }

// Dump collects everything about one task. A failing getTask is fatal; failures of
// the secondary calls are recorded in doc.Warnings so that a partial document is
// still returned.
func (d *Dumper) Dump(taskId int) (*TaskDocument, error) {
	task, err := kanboard.GetTask(d.cfg, taskId)
	if err != nil {
		return nil, fmt.Errorf("getTask %v: %w", taskId, err)
	}
	if task == nil {
		return nil, ErrNotFound{TaskId: taskId}
	}

	doc := &TaskDocument{
		Id:          task.Id,
		Url:         task.Url,
		Title:       task.Title,
		Description: task.Description,
		Status:      openClosed(task.IsActive),
		Project:     ProjectRef{Id: task.ProjectId},
		Color:       task.ColorId,
		Priority:    task.Priority,
		Score:       int(task.Score),
		Reference:   task.Reference,
		Position:    task.Position,
		Dates: Dates{
			Created:   tsPtr(task.DateCreation),
			Modified:  tsPtr(task.DateModification),
			Moved:     tsPtr(task.DateMoved),
			Started:   tsPtr(task.DateStarted),
			Due:       tsPtr(task.DateDue),
			Completed: tsPtr(task.DateCompleted),
		},
		TimeTracking:  TimeTracking{SpentHours: task.TimeSpent, EstimatedHours: task.TimeEstimated},
		Tags:          []string{},
		Metadata:      map[string]string{},
		Subtasks:      []Subtask{},
		Comments:      []Comment{},
		Attachments:   []Attachment{},
		Links:         []Link{},
		ExternalLinks: []ExternalLink{},
		FetchedAt:     time.Now().Format(time.RFC3339),
	}
	warn := func(what string, err error) {
		msg := fmt.Sprintf("%v: %v", what, err)
		slog.Warn(msg, "task_id", taskId)
		doc.Warnings = append(doc.Warnings, msg)
	}

	if task.RecurrenceStatus != 0 {
		doc.Recurrence = &Recurrence{
			Status:    task.RecurrenceStatus,
			Trigger:   task.RecurrenceTrigger,
			Factor:    task.RecurrenceFactor,
			Timeframe: int(task.RecurrenceTimeframe),
			Basedate:  derefInt(task.RecurrenceBasedate),
			ParentId:  anyToIntPtr(task.RecurrenceParent),
			ChildId:   anyToIntPtr(task.RecurrenceChild),
		}
	}
	if s, ok := task.ExternalProvider.(string); ok && s != "" {
		uri, _ := task.ExternalUri.(string)
		doc.External = &ExternalTask{Provider: s, Uri: uri}
	}

	// --- reference lookups ---
	if d.want("project") {
		if project, err := d.projects.get(task.ProjectId, func() (*kanboard.KbResponseProject, error) {
			return kanboard.GetProjectById(d.cfg, task.ProjectId)
		}); err != nil {
			warn("getProjectById", err)
		} else if project != nil {
			doc.Project = ProjectRef{
				Id:         int(project.Id),
				Name:       project.Name,
				Identifier: project.Identifier,
				BoardUrl:   project.Url.Board,
			}
		}
	}
	if d.want("column") {
		if col, err := d.columns.get(task.ColumnId, func() (*kanboard.KbResponseColumn, error) {
			return kanboard.GetColumn(d.cfg, task.ColumnId)
		}); err != nil {
			warn("getColumn", err)
		} else if col != nil {
			doc.Column = &NamedRef{Id: int(col.Id), Name: col.Title}
		}
	}
	if task.SwimlaneId != 0 && d.want("swimlane") {
		if sw, err := d.swimlanes.get(task.SwimlaneId, func() (*kanboard.KbResponseSwimlane, error) {
			return kanboard.GetSwimlane(d.cfg, task.SwimlaneId)
		}); err != nil {
			warn("getSwimlane", err)
		} else if sw != nil {
			doc.Swimlane = &NamedRef{Id: int(sw.Id), Name: sw.Name}
		}
	}
	if task.CategoryId != 0 && d.want("category") {
		if cat, err := d.categories.get(task.CategoryId, func() (*kanboard.KbResponseCategory, error) {
			return kanboard.GetCategory(d.cfg, task.CategoryId)
		}); err != nil {
			warn("getCategory", err)
		} else if cat != nil {
			doc.Category = &NamedRef{Id: int(cat.Id), Name: cat.Name}
		}
	}
	if d.want("owner") {
		doc.Owner = d.user(task.OwnerId, task.ProjectId, warn)
	}
	// Without the Group_assign plugin, getTask has no owner_gp/owner_ms, so they are 0
	// and the plugin's procedures are never called.
	if task.OwnerGp != 0 && d.want("assigned_group") {
		doc.AssignedGroup = d.group(task.OwnerGp, warn)
	}
	if task.OwnerMs != 0 && d.want("other_assignees") {
		doc.OtherAssignees = d.otherAssignees(taskId, warn)
	}
	if d.want("creator") {
		doc.Creator = d.user(task.CreatorId, task.ProjectId, warn)
	}

	// --- tags & metadata ---
	if d.want("tags") {
		if tags, err := kanboard.GetTaskTags(d.cfg, taskId); err != nil {
			warn("getTaskTags", err)
		} else {
			for _, name := range tags {
				doc.Tags = append(doc.Tags, name)
			}
		}
	}
	if d.want("metadata") {
		if meta, err := kanboard.GetTaskMetadata(d.cfg, taskId); err != nil {
			warn("getTaskMetadata", err)
		} else {
			doc.Metadata = meta
		}
	}

	// --- subtasks ---
	if d.want("subtasks") {
		if subtasks, err := kanboard.GetAllSubtasks(d.cfg, taskId); err != nil {
			warn("getAllSubtasks", err)
		} else {
			for _, st := range subtasks {
				doc.Subtasks = append(doc.Subtasks, SubtaskFrom(st))
			}
		}
	}

	// --- attachments (before comments: comment text may embed them) ---
	attByID := make(map[int]*Attachment)
	if d.want("attachments") || d.want("comments") {
		if files, err := kanboard.GetAllTaskFiles(d.cfg, taskId); err != nil {
			warn("getAllTaskFiles", err)
		} else {
			for _, f := range files {
				att := Attachment{
					Id:         f.Id,
					Name:       f.Name,
					SizeBytes:  f.Size,
					IsImage:    f.IsImage,
					Uploaded:   tsPtr(f.Date),
					UploadedBy: userFromParts(f.UserId, f.Username, f.UserName),
				}
				if d.opts.DownloadDir != "" && d.want("attachments") {
					d.download(taskId, f, &att)
				}
				doc.Attachments = append(doc.Attachments, att)
				attByID[att.Id] = &doc.Attachments[len(doc.Attachments)-1]
			}
		}
	}

	// --- comments ---
	if d.want("comments") {
		if comments, err := kanboard.GetAllComments(d.cfg, taskId); err != nil {
			warn("getAllComments", err)
		} else {
			for _, c := range comments {
				cm := Comment{
					Id:         c.Id,
					Created:    tsPtr(c.DateCreation),
					Modified:   tsPtr(c.DateModification),
					Author:     UserRef{Id: c.UserId, Username: c.Username, Name: c.Name, Email: c.Email},
					Visibility: c.Visibility,
				}
				cm.Content, cm.AttachmentIds = rewriteEmbeddedFiles(c.Comment, appBaseUrl(d.cfg.ApiUrl), attByID)
				doc.Comments = append(doc.Comments, cm)
			}
			if n := d.opts.MaxComments; n > 0 && len(doc.Comments) > n {
				doc.CommentsOmitted = len(doc.Comments) - n
				doc.Comments = doc.Comments[len(doc.Comments)-n:]
			}
		}
	}

	// --- links ---
	if d.want("links") {
		if links, err := kanboard.GetAllTaskLinks(d.cfg, taskId); err != nil {
			warn("getAllTaskLinks", err)
		} else {
			for _, l := range links {
				doc.Links = append(doc.Links, Link{
					Id:       l.Id,
					Relation: l.Label,
					Task: LinkedTask{
						Id:       l.TaskId,
						Title:    l.Title,
						Status:   openClosed(l.IsActive),
						Project:  NamedRef{Id: l.ProjectId, Name: l.ProjectName},
						Column:   l.ColumnTitle,
						Assignee: userFromParts(l.TaskAssigneeId, l.TaskAssigneeUsername, l.TaskAssigneeName),
						Dates: LinkedDates{
							Started:   tsPtr(l.DateStarted),
							Due:       tsPtr(l.DateDue),
							Completed: tsPtr(l.DateCompleted),
						},
						TimeTracking: TimeTracking{SpentHours: l.TaskTimeSpent, EstimatedHours: l.TaskTimeEstimated},
					},
				})
			}
		}
	}
	if d.want("external_links") {
		if ext, err := kanboard.GetAllExternalTaskLinks(d.cfg, taskId); err != nil {
			warn("getAllExternalTaskLinks", err)
		} else {
			for _, l := range ext {
				doc.ExternalLinks = append(doc.ExternalLinks, ExternalLink{
					Id:       l.Id,
					Type:     l.LinkType,
					Relation: l.Dependency,
					Title:    l.Title,
					Url:      l.Url,
					Created:  tsPtr(l.DateCreation),
					Modified: tsPtr(l.DateModification),
					Creator:  userFromParts(l.CreatorId, l.CreatorUsername, l.CreatorName),
				})
			}
		}
	}

	return doc, nil
}

// want reports whether a top-level field was requested (no Options.Fields = all).
func (d *Dumper) want(field string) bool {
	return len(d.opts.Fields) == 0 || slices.Contains(d.opts.Fields, field)
}

func (d *Dumper) download(taskId int, f kanboard.KbResponseTaskFile, att *Attachment) {
	saved, err := SaveAttachment(d.cfg, d.opts.DownloadDir, d.opts.MaxDownloadBytes, taskId, f)
	if err != nil {
		att.DownloadError = err.Error()
		return
	}
	att.LocalPath = saved.Path
	slog.Info("downloaded attachment", "task_id", taskId, "file_id", f.Id, "path", saved.Path, "bytes", saved.Size)
}

// user resolves a user id via the API (cached). Id 0 means "nobody". Misses are
// looked up under d.mu: few distinct users, and getUserForbidden is decided once.
func (d *Dumper) user(id int, projectId int, warn func(string, error)) *UserRef {
	if id == 0 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if u, ok := d.users[id]; ok {
		return u
	}
	if !d.getUserForbidden {
		u, err := kanboard.GetUser(d.cfg, id)
		if err == nil {
			ref := &UserRef{Id: id}
			if u != nil {
				ref = &UserRef{Id: u.Id, Username: u.Username, Name: u.Name, Email: u.Email}
			}
			d.users[id] = ref
			return ref
		}
		if !kanboard.IsForbidden(err) {
			warn(fmt.Sprintf("getUser %v", id), err)
			return &UserRef{Id: id}
		}
		d.getUserForbidden = true
	}
	// A personal token of a non-admin user: only the display name of project members.
	pu, ok := d.projectUsers[projectId]
	if !ok {
		pu.names, pu.err = kanboard.GetProjectUsers(d.cfg, projectId)
		d.projectUsers[projectId] = pu
		if pu.err != nil {
			warn(fmt.Sprintf("getProjectUsers %v", projectId), pu.err)
		}
	}
	if pu.err != nil {
		return &UserRef{Id: id}
	}
	name, ok := pu.names[id]
	if !ok {
		warn(fmt.Sprintf("user %v", id), fmt.Errorf(
			"getUser is admin-only and the user is not a member of project %v", projectId))
		return &UserRef{Id: id}
	}
	ref := &UserRef{Id: id, Name: name}
	d.users[id] = ref
	return ref
}

// group resolves the id of a Group_assign group to its name (cached). getGroup is
// admin-only, so a non-admin personal token gets only the id.
func (d *Dumper) group(id int, warn func(string, error)) *NamedRef {
	d.mu.Lock()
	defer d.mu.Unlock()
	if g, ok := d.groups[id]; ok {
		return g
	}
	if d.getGroupForbidden {
		warn("assigned_group", errGroupNameForbidden)
		return &NamedRef{Id: id}
	}
	g, err := kanboard.GetGroup(d.cfg, id)
	switch {
	case kanboard.IsForbidden(err):
		d.getGroupForbidden = true
		warn("assigned_group", errGroupNameForbidden)
		return &NamedRef{Id: id}
	case err != nil:
		warn(fmt.Sprintf("getGroup %v", id), err)
		return &NamedRef{Id: id}
	}
	ref := &NamedRef{Id: id}
	if g != nil {
		ref.Name = g.Name
	}
	d.groups[id] = ref
	return ref
}

var errGroupNameForbidden = errors.New("only the group id is known, looking up a group (getGroup) is admin-only")

// otherAssignees returns the "Other Assignees" of a task, which needs the
// Group_assign plugin 1.8.4 or newer on the server.
func (d *Dumper) otherAssignees(taskId int, warn func(string, error)) []UserRef {
	d.mu.Lock()
	missing := d.noTaskGroupAssignFn
	d.mu.Unlock()
	if missing {
		warn("other_assignees", errNoTaskGroupAssign)
		return nil
	}
	ga, err := kanboard.GetTaskGroupAssign(d.cfg, taskId)
	switch {
	case kanboard.IsMethodNotFound(err):
		d.mu.Lock()
		d.noTaskGroupAssignFn = true
		d.mu.Unlock()
		warn("other_assignees", errNoTaskGroupAssign)
		return nil
	case err != nil:
		warn("getTaskGroupAssign", err)
		return nil
	case ga == nil:
		return nil
	}
	var users []UserRef
	for _, u := range ga.OtherAssignees {
		users = append(users, UserRef{Id: u.Id, Username: u.Username, Name: u.Name, Email: u.Email})
	}
	return users
}

var errNoTaskGroupAssign = errors.New("the task has other assignees, but the server cannot list them: " +
	"that needs the Group_assign plugin 1.8.4 or newer (getTaskGroupAssign)")

// --- helpers ---

func openClosed(isActive bool) string {
	if isActive {
		return "open"
	}
	return "closed"
}

// SubtaskFrom converts a subtask of getAllSubtasks (it has the assignee's names).
func SubtaskFrom(st kanboard.KbResponseSubtask) Subtask {
	return Subtask{
		Id:           st.Id,
		Title:        st.Title,
		Status:       subtaskStatus(st.Status),
		Assignee:     userFromParts(st.UserId, st.Username, st.Name),
		TimeTracking: TimeTracking{SpentHours: st.TimeSpent, EstimatedHours: st.TimeEstimated},
	}
}

func subtaskStatus(s int) string {
	switch s {
	case 0:
		return "todo"
	case 1:
		return "in_progress"
	case 2:
		return "done"
	}
	return fmt.Sprintf("unknown(%v)", s)
}

func userFromParts(id int, username *string, name *string) *UserRef {
	if id == 0 {
		return nil
	}
	return &UserRef{Id: id, Username: derefStr(username), Name: derefStr(name)}
}

// tsPtr converts a unix timestamp (int or *int) to RFC3339 in local time; 0/nil -> nil.
func tsPtr[T int | *int](v T) *string {
	var n int
	switch x := any(v).(type) {
	case int:
		n = x
	case *int:
		if x == nil {
			return nil
		}
		n = *x
	}
	if n == 0 {
		return nil
	}
	s := time.Unix(int64(n), 0).Format(time.RFC3339)
	return &s
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func anyToIntPtr(v interface{}) *int {
	switch x := v.(type) {
	case float64:
		n := int(x)
		return &n
	case int:
		return &x
	}
	return nil
}
