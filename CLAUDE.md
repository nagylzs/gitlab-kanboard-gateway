# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Three Go binaries sharing one config file and one Kanboard JSON-RPC client, no database. Dependencies:
`go-flags` and `yaml.v3`, plus the official MCP Go SDK (`modelcontextprotocol/go-sdk`, with `jsonschema-go`) for
`kanboard-mcp`. The SDK is why `go.mod` requires Go 1.25.

- **`gitlab-kanboard-gateway`** (daemon): receives GitLab **push** webhook events over HTTP, scans commit
  messages for Kanboard task references (configurable regexps), and posts a comment on each referenced task.
- **`kanboard-task`** (CLI): dumps one or more tasks as agent-friendly JSON (description, comments,
  attachments, subtasks, links, resolved names). Built for AI agents that need to read tickets. With
  `-w/--writable` its go-flags subcommands (`create-task`, `comment`, `edit-comment`, `upload`, `link`,
  `unlink`, `add-url`, `remove-url`, `assign`, `color`, `move`, `close`, `open`, `add-subtask`, `edit-subtask`,
  `remove-subtask`) change Kanboard; without it, it must never call
  a Kanboard procedure that modifies data.
- **`kanboard-mcp`** (MCP server over stdio): the same data as MCP tools `get_task` (with `fields`
  and `max_comments`), `search_tasks`, `get_attachment`, `download_attachments` and `list_task_colors`. Same read-only rule as
  `kanboard-task`: the write tools (`internal/mcpserver/write.go`) are registered only with `--writable`.
  Without it, `download_attachments` is the only tool that writes, and only local files below the
  server's `--download-dir` (default `kanboard-mcp/attachments` in the user cache dir); the agent never
  chooses a path.

Writes from both go through `internal/taskedit` only. Its safety rules are deliberate, keep them: nothing
deletes a task, comment or attachment; agent-written text gets the `--signature` footer;
`UpdateComment` edits only the server user's own comments that carry a footer (and needs a signature);
`UploadFiles` reads only below the upload dir through an `os.Root` (an agent reading untrusted tickets
must not be able to publish arbitrary local files); `remove_*` checks that the link belongs to the task.

## Commands

```bash
go build ./...                 # compile everything
go vet ./...                   # only static check used (no linter config; vet is currently clean)
go run ./cmd/gitlab-kanboard-gateway -v -c config.yml   # run locally (needs a real Kanboard + a config file)
go run ./cmd/gitlab-kanboard-gateway --info             # prints example config + template arg docs, then exits
go run ./cmd/kanboard-task -c assets/config.yml 13670   # dump a task as JSON (read-only, safe to run)
go run ./cmd/kanboard-task --info                       # documents every output field
go run ./cmd/kanboard-mcp --info                        # documents the MCP tools
./scripts/build.sh             # build for host OS/arch into dist/<os>/<arch>/ with version ldflags
./scripts/build.sh all         # cross-build linux+windows x amd64+386, darwin x amd64+arm64 into dist/
go test ./...                  # unit tests (taskdump, taskedit) + MCP tool tests against a fake Kanboard (mcpserver)
```

Tests: `internal/kanboard` (`TestRpcAnswerAfterPhpNotice`, `TestDecodeColorList`), `internal/taskdump` (`TestRewriteEmbeddedFiles`, `TestSanitizeFileName*`), `internal/taskedit`
(signature footer, name and color matching) and `internal/mcpserver`, which connects an SDK client
over in-memory transports to the server, backed by an `httptest` fake of the Kanboard JSON-RPC endpoint (no
network, no credentials; `write_test.go` covers the write tools, `color_test.go` the color tools). CI (`.github/workflows/go.yml`) does not run tests and only builds
linux/amd64, windows/amd64 and darwin/arm64 with the same `-ldflags -X ...internal/version.{Built,Commit,Branch}`
pattern that `scripts/build.sh` uses. If you add a version field or a new `cmd/`, update both (the `cmds=` list in the
script and the per-binary build steps in the workflow). Both build `cmd/<name>/<name>.go` as a single file, so
each `cmd/` package must stay one file; put the logic in `internal/`.

`assets/config.yml` (a symlink to the developer's real config) points at a live Kanboard server. It is fine to use
it for **read-only** probing (`getTask`, `getAllComments`, ...) while developing, but never call a procedure that
creates, updates or removes anything there, and never run the write commands/tools with it.

Test writes against a throwaway Kanboard in Docker instead: `kanboard/kanboard:v1.2.54` with
`DATABASE_URL=postgres://...` pointing at a `postgres` container. Use PostgreSQL, not the image's default
SQLite: SQLite returns booleans as 0/1, which the client's `bool` fields (matching the live server) cannot
decode. The application token is in the `settings` table (`option='api_token'`); create a non-admin
user and add it to a project to test personal-token behaviour (several procedures are admin-only for it).

`assets/config.yml` is gitignored on purpose: that's where the developer keeps a real config with credentials.
`assets/config_example.yml` is the committed example and is `go:embed`ded into the binary for `--info`, so keep
it valid YAML and keep its comments accurate; it doubles as the user-facing config documentation.

## Architecture

Three goroutines wired together in `cmd/gitlab-kanboard-gateway/gitlab-kanboard-gateway.go`, communicating
through one global channel:

1. **`internal/websrv`** – `net/http` server on `Webhook.ListenAddress`. Rejects non-POST, checks the
   `X-Gitlab-Token` header against `Webhook.SecretToken` (skipped if empty), decodes the body as
   `webhooks.PushEvent`, rejects anything whose `event_name != "push"`, sets `CanRetry = true`, and pushes the
   event into `webhooks.PushQueue` (buffered chan, cap 1000, 1s enqueue timeout → HTTP 500 if full).
2. **`internal/processor`** – single consumer loop (`Processor.Run`): each iteration calls `refreshCache()` then
   `runOnce()` (which blocks up to 1s waiting on the queue).
   - `refreshCache` reloads *all* projects and *all* tasks of every project from Kanboard into an in-memory
     `map[taskId]KbResponseTask`. It runs at most every `DefRefreshInterval`, or every `MinRefreshInterval`
     if there are events waiting for retry, and is self-throttled to ≥10× the last refresh duration.
   - `runOnce` filters the event's `Ref` against `Kanboard.Refs` patterns, then applies each `Kanboard.TaskRefs`
     regexp to every commit message. **Capture group 1 must be the integer task id.** One comment per
     (commit, task) pair even if a commit references the same task twice. If a referenced task id is not in the
     cache and `CanRetry` is set, the whole event is parked in `afterRefresh` and re-queued once after the next
     cache refresh (with `CanRetry = false`), so a task created just before the push still gets its comment.
   - Comment text comes from the `CommentTemplate` (Go `text/template`, parsed once at config load) executed
     with `processor.TemplateArgs{Event, Commit, Task}`; on template error it falls back to a hard-coded
     message. Output must be Markdown (Kanboard renders comments as Markdown).
3. **`internal/signal`** – SIGINT/SIGTERM → atomic stop flag polled by `main` and the processor loop. A bad
   regexp match (no capture group / non-integer) calls `signal.Stop(1)` and terminates the whole process.

Supporting packages:

- **`internal/config`** – YAML → `Config`. `LoadConfig` validates the full gateway config;
  `LoadKanboardConfig` reads only the `Kanboard` connection keys for the read-only tool. Note the `*String` fields (`TaskRefsStrings`, `MinRefreshIntervalString`,
  `CommentTemplateString`, …) are the raw YAML values; `LoadConfig` compiles/parses them into the sibling typed
  fields (`TaskRefPatterns`, `MinRefreshInterval`, `CommentTemplate`) and validates them. Add new settings
  following that same raw+parsed pair pattern. CLI flags live here too (`GatewayOpts`, parsed with `go-flags`).
- **`internal/kanboard`** – thin JSON-RPC 2.0 client. `WebClientRpcCall[REQ, RESP]` in `rpc.go` does the
  generic POST with HTTP basic auth (`Username` `"jsonrpc"` + the application API token, or, for `kanboard-task`
  only, a real login + personal access token: see `KanboardConfig.IsUserAuth`), checks for
  an RPC `error` object, then unmarshals into the typed response. An answer that PHP prefixed with a notice
  (display_errors on, e.g. a plugin's deprecation warning on PHP 8.4+) is still accepted, with a log warning,
  because the call did run (`splitPhpNotice`; failing would make a retried write happen twice). Each API method is its own file
  (`get_task.go`, `get_all_comments.go`, `create_comment.go`, ...). New read calls use the generic
  `KbRequest[P]` / `KbResponse[R]` envelopes plus a `Kb*IdParam` struct (see `rpc_types.go`); result structs for
  the task-detail procedures live in `rpc_types_details.go`. Write calls use `writeId` / `writeOk`
  (`rpc_write.go`): Kanboard answers a refused write with `false` (sometimes `0`) and no reason, which
  becomes `ErrRefused`; check inputs before the call so the user gets a useful message. **Field types follow what the server actually
  returns, not the API docs**: the docs show every value as a string, but the Kanboard this is tested against
  (v1.2.54) returns ints/bools (see commits 4af9c6d and 4431f42). Older Kanboard releases returned strings and
  are unsupported; never copy field types from the documentation examples, probe the real server instead. Nullable dates are `*int`; "not found" lookups return `result: null`, which
  the wrappers surface as a nil pointer with no error. Empty PHP arrays may serialize as `[]` instead of `{}`
  (tags, metadata), handled by `decodeStringMap`. RPC error objects come back as `*RpcError`; `IsForbidden`
  detects the 403 a personal token gets for admin-only procedures (`getUser`, `getAllProjects`) and for
  projects the user is not a member of. That project check applies to Kanboard admins too; only the
  `jsonrpc` token skips it.
- **`internal/taskdump`** – builds the `kanboard-task` output. `model.go` is the JSON schema (also documented
  in the binary's `--info` text; keep the two in sync), `dump.go` does the ~12 read calls per task, resolves
  ids to names (users, projects, columns, swimlanes and categories cached per `Dumper`; when `getUser` is
  forbidden, display names come from `getProjectUsers`); `DumpMany` dumps several tasks 8 at a time (the
  `Dumper` is safe for concurrent use: `d.mu` guards the user/group caches, `lookup` the others; the calls of
  one task stay sequential), converts unix timestamps to RFC3339 and optionally downloads
  attachments to `<dir>/<taskId>/<fileId>-<name>` (`download.go`: `SaveAttachment`, shared with
  `download_attachments`; it sanitizes the uploader-chosen name for Windows and Unix and writes through an
  `os.Root`, so neither the name nor a symlink/junction can escape `<dir>`). A failing `getTask` is fatal; any other failed call is
  appended to `warnings` and the document is still emitted. `parse_id.go` accepts numbers, `#KB123`, and task URLs.
  `search.go` implements `--search`: `searchTasks` per project (the API has no global search), run in parallel
  over the active or `--project`-selected projects (`getAllProjects` with the `jsonrpc` token, `getMyProjects`
  with a personal token), merged into a `SearchResult` (`model.go`) sorted by
  modification time. `comments.go` rewrites the relative `<img src="?controller=FileViewerController...">` tags Kanboard inserts
  for pasted screenshots into markdown images (attachments are therefore collected before comments).
  `Options.Fields` skips the API calls behind unrequested top-level fields (`Dumper.want`), and
  `Options.MaxComments` keeps the newest N comments and sets `comments_omitted`. `assigned_group` and
  `other_assignees` come from the optional Group_assign plugin: `getTask` then also returns `owner_gp`/`owner_ms`
  (0 or absent without the plugin, and then no plugin procedure is called), the group name comes from the
  admin-only `getGroup`, the users from the plugin's `getTaskGroupAssign` (1.8.4+; "Method not found" from an
  older plugin becomes a warning, see `kanboard.IsMethodNotFound`). `colors.go` (`ListColors`, for `--colors` and
  `list_task_colors`) combines `getColorList` (every valid color id with its translated name, including colors a
  plugin adds; decoded in the server's order, which a Go map would lose) with `getDefaultTaskColors` (CSS colors,
  built-in colors only) and `getDefaultTaskColor`. `select.go` derives
  `TaskFields` from the `TaskDocument` json tags (so new model fields become selectable automatically) and
  `SelectFields` encodes only the selected keys in model order; `MarshalJSON` is the non-HTML-escaping encoder.
- **`internal/taskedit`** – the changes behind `--writable` (`Editor`, shared by both binaries). Resolves
  projects/columns/swimlanes/categories/users by id or name (`resolve.go`, errors list the valid names),
  `signature.go` builds and parses the footer (`---` then `*created by X, modified by Y*`), `upload.go`
  confines uploads to the upload dir and posts one comment with markdown links to the new files. The comment
  author is `getMe` with a personal token, `Kanboard.UserId` with the `jsonrpc` token. `assign.go` sets the
  Group_assign plugin's group and other assignees (`createTaskGroupAssign` for a new task, `patchTaskGroupAssign`
  for an existing one, which needs plugin 1.8.4+; never the plugin's `updateTaskGroupAssign`, which resets the
  fields it is not given) and the owner (`updateTask` with only `owner_id`). `color.go` resolves a color id or
  name (`findColor`) and sets it (`updateTask` with only `color_id`); it reads the task back, because an automatic
  action of the project may change the color again, and then warns. Link types
  (`getAllLinks`) are admin-only for personal tokens, so it falls back to Kanboard's default labels and
  checks the created link's label.
- **`internal/mcpserver`** – the `kanboard-mcp` tools on top of `taskdump` (and `taskedit` in `write.go`). Each call builds its own `Dumper`
  (calls may run concurrently). Handler errors become MCP tool errors (`IsError`), not protocol errors, so
  the agent sees the message. Results are compact JSON text content, no `outputSchema` (field selection makes
  the shape variable). The `fields` enum and other constraints are patched into the schema that
  `jsonschema.For` infers, because struct tags can only carry descriptions.
- **`internal/webhooks`** – GitLab push-event payload structs (`pushevent.go`, field comments show example
  values) and the shared `PushQueue`.

The three struct files linked from `--info` (`processor/template_args.go`, `webhooks/pushevent.go`,
`kanboard/rpc_type_task.go`) are the public contract for what users can reference in `CommentTemplate`;
renaming fields there is a breaking config change.

Logging is `log/slog` JSON to stderr; default level is Warn, `-v` → Info, `--debug` → Debug.
