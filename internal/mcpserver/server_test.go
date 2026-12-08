package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/nagylzs/gitlab-kanboard-gateway/internal/config"
)

const fakeProject = `{"id":7,"name":"Web","is_active":true,"url":{"board":"http://kb/board/7"}}`

// fakeKanboard answers the procedures the tools use and records the called method
// names, and the parameters of the calls that change something.
type fakeKanboard struct {
	mu     sync.Mutex
	calls  []string
	writes map[string][]map[string]any
	// The server's Group_assign plugin is older than 1.8.4 (no getTaskGroupAssign or
	// patchTaskGroupAssign), or the server has no Group_assign plugin at all.
	oldGroupAssign atomic.Bool
	noGroupAssign  atomic.Bool
	// Task colors set by createTask and updateTask (default: yellow). actionColor
	// imitates an automatic action of the project that changes the color again.
	taskColors  map[int]string
	actionColor string
}

// setActionColor makes every later color change end up as color.
func (f *fakeKanboard) setActionColor(color string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actionColor = color
}

// setColor records the color a write procedure gave a task.
func (f *fakeKanboard) setColor(taskId int, params map[string]any) {
	color, ok := params["color_id"].(string)
	if !ok {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taskColors == nil {
		f.taskColors = make(map[int]string)
	}
	if f.actionColor != "" {
		color = f.actionColor
	}
	f.taskColors[taskId] = color
}

// withColor adds the task's color_id to a getTask result.
func (f *fakeKanboard) withColor(taskId int, task string) string {
	var m map[string]any
	if json.Unmarshal([]byte(task), &m) != nil || m == nil {
		return task
	}
	f.mu.Lock()
	color := f.taskColors[taskId]
	f.mu.Unlock()
	if color == "" {
		color = "yellow"
	}
	m["color_id"] = color
	data, _ := json.Marshal(m)
	return string(data)
}

// count returns how many times a procedure was called.
func (f *fakeKanboard) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

// wrote returns the parameters of the calls to a writing procedure.
func (f *fakeKanboard) wrote(method string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[method]
}

func (f *fakeKanboard) called(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Contains(f.calls, method)
}

func (f *fakeKanboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	param := func(name string) int {
		n, _ := req.Params[name].(float64)
		return int(n)
	}
	f.mu.Lock()
	f.calls = append(f.calls, req.Method)
	if f.writes == nil {
		f.writes = make(map[string][]map[string]any)
	}
	f.writes[req.Method] = append(f.writes[req.Method], req.Params)
	nWrites := len(f.writes[req.Method])
	f.mu.Unlock()

	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 24)...)
	files := map[int]string{
		5:  `{"id":5,"name":"shot.png","is_image":true,"task_id":1,"size":32}`,
		6:  `{"id":6,"name":"build.log","task_id":1,"size":11}`,
		7:  `{"id":7,"name":"huge.png","is_image":true,"task_id":1,"size":5000}`,
		8:  `{"id":8,"name":"logs.zip","task_id":1,"size":8}`,
		10: `{"id":10,"name":"..\\..\\evil:name?.txt. ","task_id":1,"size":4}`,
	}
	contents := map[int][]byte{5: png, 6: []byte("hello build"), 8: []byte("PK\x03\x04\x00\x00\x00\x00"), 10: []byte("evil")}

	plugin := map[string]bool{"createTaskGroupAssign": true, "getTaskGroupAssign": true, "patchTaskGroupAssign": true}
	if plugin[req.Method] && (f.noGroupAssign.Load() || f.oldGroupAssign.Load() && req.Method != "createTaskGroupAssign") {
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}`)
		return
	}

	result := "null"
	switch req.Method {
	case "getTask":
		switch param("task_id") {
		case 1:
			result = `{"id":1,"title":"Login fails","description":"a <b> & c","project_id":7,"is_active":true,"url":"http://kb/task/1"}`
		case 3: // Group_assign plugin fields
			result = `{"id":3,"title":"Shared","project_id":7,"is_active":true,"owner_gp":2,"owner_ms":5,"url":"http://kb/task/3"}`
		case 40:
			result = `{"id":40,"title":"New","project_id":7,"column_id":2,"swimlane_id":1,"is_active":true,"url":"http://kb/task/40"}`
		}
		result = f.withColor(param("task_id"), result)
	case "getGroup":
		if param("group_id") == 2 {
			result = `{"id":2,"external_id":"","name":"Devs"}`
		}
	case "getAllGroups":
		result = `[{"id":2,"external_id":"","name":"Devs"},{"id":5,"external_id":"","name":"Ops"}]`
	case "createTaskGroupAssign":
		result = "3" // the task with a group and other assignees
		f.setColor(3, req.Params)
	case "updateTask":
		result = "true"
		f.setColor(param("id"), req.Params)
	case "patchTaskGroupAssign":
		result = "true"
	case "getTaskGroupAssign":
		result = "false"
		if param("id") == 3 {
			result = `{"task_id":3,"group_id":2,"other_assignee_ids":[4,9],"multiselect_id":5,"other_assignees":[` +
				`{"id":4,"username":"ann","name":"Ann","email":"","is_active":true,"avatar_path":null},` +
				`{"id":9,"username":"agent","name":"Agent","email":"agent@example.com","is_active":true,"avatar_path":null}]}`
		}
	// --- procedures of the write tools ---
	case "getComment":
		switch param("comment_id") {
		case 20: // written through the server
			result = `{"id":20,"task_id":1,"user_id":9,"comment":"old\n\n---\n*created by Claude*"}`
		case 21: // written by hand by the same user
			result = `{"id":21,"task_id":1,"user_id":9,"comment":"by hand"}`
		case 22: // signed, but by another user
			result = `{"id":22,"task_id":1,"user_id":4,"name":"Ann","comment":"x\n\n---\n*created by Claude*"}`
		}
	case "createComment":
		result = "30"
	case "getAllSubtasks":
		result = "[]"
		if param("task_id") == 1 {
			result = `[{"id":11,"title":"Write tests","status":0,"task_id":1,"user_id":0,"time_estimated":2,"time_spent":0},` +
				`{"id":12,"title":"New","status":1,"task_id":1,"user_id":4,"username":"ann","name":"Ann","time_estimated":0,"time_spent":0}]`
		}
	case "createSubtask":
		result = "12"
	case "updateSubtask", "removeSubtask":
		result = "true"
	case "updateComment":
		result = "true"
	case "getColumns":
		result = `[{"id":1,"title":"Backlog"},{"id":2,"title":"Ready"}]`
	case "getActiveSwimlanes":
		result = `[{"id":1,"name":"Default swimlane","is_active":true}]`
	case "getAllCategories":
		result = `[{"id":3,"name":"Bug"}]`
	case "getProjectUsers":
		result = `{"9":"Agent","4":"Ann"}`
	case "createTask":
		result = "40"
		f.setColor(40, req.Params)
	// Built-in colors with translated names, and a color that a plugin adds; not sorted.
	case "getColorList":
		result = `{"yellow":"Sárga","red":"Piros","white_on_black":"White on Black","deep_orange":"Sötét narancs","orange":"Narancssárga"}`
	case "getDefaultTaskColors":
		result = `{"yellow":{"name":"Yellow","background":"rgb(245, 247, 196)","border":"rgb(223, 227, 45)"},` +
			`"red":{"name":"Red","background":"rgb(255, 187, 187)","border":"rgb(255, 151, 151)"},` +
			`"orange":{"name":"Orange","background":"rgb(255, 215, 179)","border":"rgb(255, 172, 98)"},` +
			`"deep_orange":{"name":"Deep Orange","background":"#ffab91","border":"#e64a19"}}`
	case "getDefaultTaskColor":
		result = `"yellow"`
	case "createTaskFile":
		result = fmt.Sprint(50 + nWrites)
	case "getAllComments":
		result = `[{"id":1,"comment":"first","username":"ann"},{"id":2,"comment":"second"},{"id":3,"comment":"third"}]`
	case "getProjectById":
		result = fakeProject
	case "getAllProjects":
		result = "[" + fakeProject + "]"
	case "searchTasks":
		result = `[{"id":1,"title":"Login fails","is_active":true,"project_id":7,"project_name":"Web"}]`
	case "getTaskFile":
		if s, ok := files[param("file_id")]; ok {
			result = s
		}
	case "getAllTaskFiles":
		if param("task_id") == 1 {
			result = "[" + files[5] + "," + files[6] + "," + files[7] + "," + files[8] + "," + files[10] + "]"
		}
	case "downloadTaskFile":
		result = fmt.Sprintf("%q", base64.StdEncoding.EncodeToString(contents[param("file_id")]))
	default:
		if strings.HasPrefix(req.Method, "getAll") {
			result = "[]"
		}
	}
	fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":%s}`, result)
}

func connect(t *testing.T) (*mcp.ClientSession, *fakeKanboard) {
	t.Helper()
	return connectOpts(t, Options{Version: "test", MaxAttachmentBytes: 1000, DownloadDir: t.TempDir(), MaxDownloadBytes: 1000})
}

func connectOpts(t *testing.T, opts Options) (*mcp.ClientSession, *fakeKanboard) {
	t.Helper()
	fake := &fakeKanboard{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	cfg := config.KanboardConfig{ApiUrl: srv.URL + "/jsonrpc.php", Username: "jsonrpc", Password: "x", UserId: 9}

	ctx := context.Background()
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	server := New(cfg, opts)
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session, fake
}

// call returns the tool result; a tool error (IsError) is returned as the text.
func call(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%v: %v", tool, err)
	}
	if len(res.Content) == 0 {
		t.Fatalf("%v: empty result", tool)
	}
	text, _ := res.Content[0].(*mcp.TextContent)
	if text == nil {
		t.Fatalf("%v: first content is %T, not text", tool, res.Content[0])
	}
	return res, text.Text
}

func TestListTools(t *testing.T) {
	session, _ := connect(t)
	res, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.Name == "download_attachments" {
			// It writes local files, but never deletes or changes anything else.
			if a := tool.Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
				t.Errorf("download_attachments must be marked as not read-only and not destructive: %#v", a)
			}
		} else if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Errorf("%v is not marked read-only", tool.Name)
		}
		if tool.Name == "get_task" {
			schema, _ := json.Marshal(tool.InputSchema)
			if !strings.Contains(string(schema), `"enum":["id","url","title"`) {
				t.Errorf("get_task fields have no enum: %s", schema)
			}
		}
	}
	slices.Sort(names)
	if want := []string{"download_attachments", "get_attachment", "get_task", "list_task_colors", "search_tasks"}; !slices.Equal(names, want) {
		t.Errorf("tools = %v, want %v", names, want)
	}
}

func TestGetTaskFieldsAndMaxComments(t *testing.T) {
	session, fake := connect(t)
	res, text := call(t, session, "get_task", map[string]any{
		"tasks": []string{"#KB1"}, "fields": []string{"comments", "title"}, "max_comments": 2,
	})
	if res.IsError {
		t.Fatal(text)
	}
	// Selected fields keep the document order, not the order of the request.
	if !strings.HasPrefix(text, `[{"id":1,"title":"Login fails","comments":[`) {
		t.Errorf("unexpected output: %s", text)
	}
	var docs []struct {
		Description     *string `json:"description"`
		Comments        []struct{ Id int }
		CommentsOmitted int `json:"comments_omitted"`
	}
	if err := json.Unmarshal([]byte(text), &docs); err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Description != nil {
		t.Fatalf("unexpected docs: %s", text)
	}
	if ids := []int{docs[0].Comments[0].Id, docs[0].Comments[1].Id}; len(docs[0].Comments) != 2 || ids[0] != 2 || ids[1] != 3 {
		t.Errorf("want the newest 2 comments (2, 3), got %s", text)
	}
	if docs[0].CommentsOmitted != 1 {
		t.Errorf("comments_omitted = %v, want 1", docs[0].CommentsOmitted)
	}
	for _, skipped := range []string{"getProjectById", "getAllSubtasks", "getAllTaskLinks", "getTaskTags"} {
		if fake.called(skipped) {
			t.Errorf("%v was called although its field was not requested", skipped)
		}
	}
	if !fake.called("getAllTaskFiles") {
		t.Error("attachments must be loaded for comments (embedded images)")
	}
}

func TestGetTaskPartialFailure(t *testing.T) {
	session, _ := connect(t)
	res, text := call(t, session, "get_task", map[string]any{"tasks": []string{"1", "2"}})
	if res.IsError {
		t.Fatal(text)
	}
	if !strings.Contains(text, `"description":"a <b> & c"`) {
		t.Errorf("markdown should not be HTML-escaped: %s", text)
	}
	if !strings.HasSuffix(text, `{"id":2,"error":"task 2 not found"}]`) {
		t.Errorf("missing error entry for task 2: %s", text)
	}
}

func TestToolErrors(t *testing.T) {
	session, _ := connect(t)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_task", map[string]any{"tasks": []string{"2"}}, "task 2 not found"},
		{"get_task", map[string]any{"tasks": []string{"1"}, "fields": []string{"bogus"}}, "fields"},
		{"get_task", map[string]any{"tasks": []string{}}, "tasks"},
		{"get_task", map[string]any{"tasks": []string{"abc"}}, "abc"},
		{"get_task", map[string]any{"tasks": []string{"1"}, "max_comments": -1}, "max_comments"},
		{"search_tasks", map[string]any{"query": ""}, "query"},
		{"get_attachment", map[string]any{"file_id": 7}, "more than the 1000 bytes"},
		{"get_attachment", map[string]any{"file_id": 8}, "cannot be shown"},
		{"get_attachment", map[string]any{"file_id": 9}, "not found"},
		{"download_attachments", map[string]any{}, "give tasks, file_ids or both"},
		{"download_attachments", map[string]any{"tasks": []string{"abc"}}, "abc"},
	}
	for _, c := range cases {
		res, text := call(t, session, c.tool, c.args)
		if !res.IsError || !strings.Contains(text, c.want) {
			t.Errorf("%v %v: IsError=%v text=%q, want an error containing %q", c.tool, c.args, res.IsError, text, c.want)
		}
	}
}

func TestSearchTasks(t *testing.T) {
	session, _ := connect(t)
	res, text := call(t, session, "search_tasks", map[string]any{"query": "login"})
	if res.IsError {
		t.Fatal(text)
	}
	var out struct {
		ProjectsSearched int `json:"projects_searched"`
		Total            int
		Tasks            []struct {
			Id  int
			Url string
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out.ProjectsSearched != 1 || out.Total != 1 || !strings.HasSuffix(out.Tasks[0].Url, "/task/1") {
		t.Errorf("unexpected search result: %s", text)
	}
}

func TestGetAttachment(t *testing.T) {
	session, _ := connect(t)
	res, _ := call(t, session, "get_attachment", map[string]any{"file_id": 5})
	if image, ok := res.Content[1].(*mcp.ImageContent); res.IsError || !ok || image.MIMEType != "image/png" {
		t.Errorf("want a png image, got %#v", res.Content)
	}
	res, _ = call(t, session, "get_attachment", map[string]any{"file_id": 6})
	if text, ok := res.Content[1].(*mcp.TextContent); res.IsError || !ok || text.Text != "hello build" {
		t.Errorf("want the text file content, got %#v", res.Content)
	}
}

type downloadOutput struct {
	Directory string
	Files     []struct {
		FileId    int    `json:"file_id"`
		TaskId    int    `json:"task_id"`
		SizeBytes int    `json:"size_bytes"`
		MimeType  string `json:"mime_type"`
		LocalPath string `json:"local_path"`
	}
	Skipped []struct {
		FileId int `json:"file_id"`
		TaskId int `json:"task_id"`
		Reason string
	}
}

func download(t *testing.T, session *mcp.ClientSession, args map[string]any) downloadOutput {
	t.Helper()
	res, text := call(t, session, "download_attachments", args)
	if res.IsError {
		t.Fatal(text)
	}
	var out downloadOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return out
}

func TestDownloadAttachments(t *testing.T) {
	dir := t.TempDir()
	session, fake := connectOpts(t, Options{DownloadDir: dir, MaxDownloadBytes: 1000})
	out := download(t, session, map[string]any{"tasks": []string{"#KB1", "2"}, "file_ids": []int{5, 9}})
	if !fake.called("getTaskFile") {
		t.Error("file_ids must be looked up with getTaskFile")
	}
	if out.Directory != dir {
		t.Errorf("directory = %q, want %q", out.Directory, dir)
	}

	// File 5 comes both from task 1 and from file_ids, and is saved once.
	want := map[int]string{
		5:  filepath.Join(dir, "1", "5-shot.png"),
		6:  filepath.Join(dir, "1", "6-build.log"),
		8:  filepath.Join(dir, "1", "8-logs.zip"),
		10: filepath.Join(dir, "1", "10-_.._evil_name_.txt"),
	}
	if len(out.Files) != len(want) {
		t.Errorf("saved %d files, want %d: %+v", len(out.Files), len(want), out.Files)
	}
	for _, f := range out.Files {
		if f.LocalPath != want[f.FileId] || f.TaskId != 1 {
			t.Errorf("file %v saved as %q (task %v), want %q", f.FileId, f.LocalPath, f.TaskId, want[f.FileId])
			continue
		}
		data, err := os.ReadFile(f.LocalPath)
		if err != nil || len(data) != f.SizeBytes {
			t.Errorf("file %v: %v, %d bytes on disk, size_bytes %d", f.FileId, err, len(data), f.SizeBytes)
		}
		if f.FileId == 5 && f.MimeType != "image/png" {
			t.Errorf("mime_type of the png = %q", f.MimeType)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "1")); len(entries) != len(want) {
		t.Errorf("%d entries in the task directory, want %d (temporary files left behind?)", len(entries), len(want))
	}

	reasons := map[string]string{}
	for _, s := range out.Skipped {
		reasons[fmt.Sprintf("task %v file %v", s.TaskId, s.FileId)] = s.Reason
	}
	for key, reason := range map[string]string{
		"task 1 file 7": "exceeds limit 1000 bytes",
		"task 2 file 0": "task 2 not found",
		"task 0 file 9": "attachment 9 not found",
	} {
		if !strings.Contains(reasons[key], reason) {
			t.Errorf("%v: reason %q, want one containing %q (skipped: %+v)", key, reasons[key], reason, out.Skipped)
		}
	}
	if len(out.Skipped) != 3 {
		t.Errorf("skipped %d, want 3: %+v", len(out.Skipped), out.Skipped)
	}
}

func TestDownloadAttachmentsStaysInDirectory(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	// A link planted in the download directory must not redirect the writes.
	if err := os.Symlink(outside, filepath.Join(dir, "1")); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	session, _ := connectOpts(t, Options{DownloadDir: dir})
	out := download(t, session, map[string]any{"file_ids": []int{6}})
	if len(out.Files) != 0 || len(out.Skipped) != 1 {
		t.Errorf("want the file skipped, got %+v", out)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote outside the download directory: %v", entries)
	}
}

func TestDownloadAttachmentsWithoutDirectory(t *testing.T) {
	session, _ := connectOpts(t, Options{})
	res, text := call(t, session, "download_attachments", map[string]any{"file_ids": []int{6}})
	if !res.IsError || !strings.Contains(text, "--download-dir") {
		t.Errorf("want an error about the missing directory, got IsError=%v %q", res.IsError, text)
	}
}

// groupAssignDoc is the part of a get_task entry that the Group_assign plugin fills.
type groupAssignDoc struct {
	Id            int
	AssignedGroup *struct {
		Id   int
		Name string
	} `json:"assigned_group"`
	OtherAssignees []struct {
		Id       int
		Username string
	} `json:"other_assignees"`
	Warnings []string
}

func getGroupAssignDocs(t *testing.T, session *mcp.ClientSession, args map[string]any) ([]groupAssignDoc, string) {
	t.Helper()
	res, text := call(t, session, "get_task", args)
	if res.IsError {
		t.Fatal(text)
	}
	var docs []groupAssignDoc
	if err := json.Unmarshal([]byte(text), &docs); err != nil {
		t.Fatal(err)
	}
	return docs, text
}

func TestGetTaskGroupAssign(t *testing.T) {
	session, fake := connect(t)
	docs, text := getGroupAssignDocs(t, session, map[string]any{"tasks": []string{"3", "1"}})
	if len(docs) != 2 {
		t.Fatalf("want 2 tasks: %s", text)
	}
	shared := docs[0]
	if g := shared.AssignedGroup; g == nil || g.Id != 2 || g.Name != "Devs" {
		t.Errorf("assigned_group = %+v, want {2 Devs}: %s", g, text)
	}
	if o := shared.OtherAssignees; len(o) != 2 || o[0].Username != "ann" || o[1].Id != 9 {
		t.Errorf("other_assignees = %+v, want ann and agent: %s", o, text)
	}
	if len(shared.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", shared.Warnings)
	}
	// Task 1 has no owner_gp/owner_ms (as on a server without the plugin): the
	// fields are left out and the plugin's procedure is not called for it.
	if _, plain, _ := strings.Cut(text, `{"id":1,`); strings.Contains(plain, "assigned_group") || strings.Contains(plain, "other_assignees") {
		t.Errorf("task 1 should have no group fields: %s", text)
	}
	if n := fake.count("getTaskGroupAssign"); n != 1 {
		t.Errorf("getTaskGroupAssign called %v times, want 1 (only for task 3)", n)
	}

	session, fake = connect(t)
	getGroupAssignDocs(t, session, map[string]any{"tasks": []string{"3"}, "fields": []string{"title"}})
	for _, skipped := range []string{"getGroup", "getTaskGroupAssign"} {
		if fake.called(skipped) {
			t.Errorf("%v was called although its field was not requested", skipped)
		}
	}
}

func TestGetTaskGroupAssignOldPlugin(t *testing.T) {
	session, fake := connect(t)
	fake.oldGroupAssign.Store(true)
	docs, text := getGroupAssignDocs(t, session, map[string]any{"tasks": []string{"3"}})
	if len(docs) != 1 {
		t.Fatalf("want 1 task: %s", text)
	}
	doc := docs[0]
	if g := doc.AssignedGroup; g == nil || g.Name != "Devs" {
		t.Errorf("the group comes from getTask and should still be there: %s", text)
	}
	if doc.OtherAssignees != nil {
		t.Errorf("other_assignees should be left out: %s", text)
	}
	if len(doc.Warnings) != 1 || !strings.Contains(doc.Warnings[0], "Group_assign plugin 1.8.4") {
		t.Errorf("want a warning about the plugin version, got %v", doc.Warnings)
	}
}

// The tasks of one call are fetched in parallel, but come back in the requested
// order; the project (shared by all) and a repeated task are fetched once.
func TestGetTaskManyKeepsOrderAndCaches(t *testing.T) {
	session, fake := connect(t)
	res, text := call(t, session, "get_task", map[string]any{
		"tasks": []string{"40", "1", "2", "3", "#KB1"}, "fields": []string{"title", "project"},
	})
	if res.IsError {
		t.Fatal(text)
	}
	var docs []struct {
		Id    int    `json:"id"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &docs); err != nil {
		t.Fatal(err)
	}
	var ids []int
	for _, d := range docs {
		ids = append(ids, d.Id)
	}
	if !slices.Equal(ids, []int{40, 1, 2, 3, 1}) || docs[2].Error == "" {
		t.Errorf("unexpected output: %s", text)
	}
	if n := fake.count("getProjectById"); n != 1 {
		t.Errorf("getProjectById called %v times, want 1", n)
	}
	if n := fake.count("getTask"); n != 4 {
		t.Errorf("getTask called %v times, want 4 (task 1 only once)", n)
	}
}
