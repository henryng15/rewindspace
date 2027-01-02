package proto

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// goldenDir is shared with the TypeScript tests (extension/src/protocol.test.ts).
const goldenDir = "../../testdata/protocol"

// goldenAbsent names, by golden file, the fields that the file leaves out,
// by their path in the field check: an omitempty field of an action of a
// kind that never sets it, so a sample shows the real shape of each kind.
// Another golden file holds each of them (T1.4.7 review).
var goldenAbsent = map[string][]string{
	MethodTimelineGaps + ".result.json": {"$.gaps[1].to_ms", "$.gaps[0].scope"},
	MethodTimelineList + ".result.json": {"$.actions[0].ended_seq", "$.actions[0].ended_at_ms", "$.actions[0].path", "$.actions[1].barrier_ok"},
	MethodActionGet + ".result.json":    {"$.action.barrier_ok"},
}

// goldens maps every golden file to the Go type it must decode into.
var goldens = []struct {
	file  string
	value func() any
}{
	{MethodHello + ".params.json", func() any { return new(HelloParams) }},
	{MethodHello + ".result.json", func() any { return new(HelloResult) }},
	{MethodStatus + ".params.json", func() any { return new(StatusParams) }},
	{MethodStatus + ".result.json", func() any { return new(StatusResult) }},
	{MethodShutdown + ".params.json", func() any { return new(ShutdownParams) }},
	{MethodShutdown + ".result.json", func() any { return new(ShutdownResult) }},
	{MethodWorkspaceProbe + ".params.json", func() any { return new(WorkspaceProbeParams) }},
	{MethodWorkspaceProbe + ".result.json", func() any { return new(WorkspaceProbeResult) }},
	{MethodWorkspaceRegister + ".params.json", func() any { return new(WorkspaceRegisterParams) }},
	{MethodWorkspaceRegister + ".result.json", func() any { return new(WorkspaceRegisterResult) }},
	{MethodSettingsSet + ".params.json", func() any { return new(SettingsSetParams) }},
	{MethodSettingsSet + ".result.json", func() any { return new(SettingsSetResult) }},
	{MethodWorkspaceStatus + ".params.json", func() any { return new(WorkspaceStatusParams) }},
	{MethodWorkspaceStatus + ".result.json", func() any { return new(WorkspaceStatusResult) }},
	{MethodCheckpointBarrier + ".params.json", func() any { return new(CheckpointBarrierParams) }},
	{MethodCheckpointBarrier + ".result.json", func() any { return new(CheckpointBarrierResult) }},
	{MethodWorkspaceUnregister + ".params.json", func() any { return new(WorkspaceUnregisterParams) }},
	{MethodWorkspaceUnregister + ".result.json", func() any { return new(WorkspaceUnregisterResult) }},
	{MethodWorkspacePause + ".params.json", func() any { return new(WorkspacePauseParams) }},
	{MethodWorkspacePause + ".result.json", func() any { return new(WorkspacePauseResult) }},
	{MethodWorkspaceResume + ".params.json", func() any { return new(WorkspaceResumeParams) }},
	{MethodWorkspaceResume + ".result.json", func() any { return new(WorkspaceResumeResult) }},
	{MethodHistoryPurgePrepare + ".params.json", func() any { return new(HistoryPurgePrepareParams) }},
	{MethodHistoryPurgePrepare + ".result.json", func() any { return new(HistoryPurgePrepareResult) }},
	{MethodHistoryPurge + ".params.json", func() any { return new(HistoryPurgeParams) }},
	{MethodHistoryPurge + ".result.json", func() any { return new(HistoryPurgeResult) }},
	{MethodTimelineList + ".params.json", func() any { return new(TimelineListParams) }},
	{MethodTimelineList + ".result.json", func() any { return new(TimelineListResult) }},
	{MethodTimelineGaps + ".params.json", func() any { return new(TimelineGapsParams) }},
	{MethodTimelineGaps + ".result.json", func() any { return new(TimelineGapsResult) }},
	{MethodEventsIngest + ".params.json", func() any { return new(EventsIngestParams) }},
	{MethodEventsIngest + ".result.json", func() any { return new(EventsIngestResult) }},
	{MethodRestorePlan + ".params.json", func() any { return new(RestorePlanParams) }},
	{MethodRestorePlan + ".result.json", func() any { return new(RestorePlanResult) }},
	{MethodRestoreApply + ".params.json", func() any { return new(RestoreApplyParams) }},
	{MethodRestoreApply + ".result.json", func() any { return new(RestoreApplyResult) }},
	{MethodRestoreUndo + ".params.json", func() any { return new(RestoreUndoParams) }},
	{MethodRestoreUndo + ".result.json", func() any { return new(RestoreUndoResult) }},
	{MethodRestoreList + ".params.json", func() any { return new(RestoreListParams) }},
	{MethodRestoreList + ".result.json", func() any { return new(RestoreListResult) }},
	{MethodActionGet + ".params.json", func() any { return new(ActionGetParams) }},
	{MethodActionGet + ".result.json", func() any { return new(ActionGetResult) }},
	{MethodFileHistory + ".params.json", func() any { return new(FileHistoryParams) }},
	{MethodFileHistory + ".result.json", func() any { return new(FileHistoryResult) }},
	{MethodObjectRead + ".params.json", func() any { return new(ObjectReadParams) }},
	{MethodObjectRead + ".result.json", func() any { return new(ObjectReadResult) }},
	{MethodWorkspaceReport + ".params.json", func() any { return new(WorkspaceReportParams) }},
	{MethodWorkspaceReport + ".result.json", func() any { return new(WorkspaceReportResult) }},
	{MethodStorageUsage + ".params.json", func() any { return new(StorageUsageParams) }},
	{MethodStorageUsage + ".result.json", func() any { return new(StorageUsageResult) }},
	{MethodStorageGC + ".params.json", func() any { return new(StorageGCParams) }},
	{MethodStorageGC + ".result.json", func() any { return new(StorageGCResult) }},
	{MethodCheckpointCreate + ".params.json", func() any { return new(CheckpointCreateParams) }},
	{MethodCheckpointCreate + ".result.json", func() any { return new(CheckpointCreateResult) }},
	{NotifyStatusChanged + ".params.json", func() any { return new(StatusChangedParams) }},
	{NotifyActionRisky + ".params.json", func() any { return new(ActionRiskyParams) }},
	{NotifyRestoreProgress + ".params.json", func() any { return new(RestoreProgressParams) }},
	{NotifyStorageGCFinished + ".params.json", func() any { return new(StorageGCFinishedParams) }},
	{"error.protocol_mismatch.data.json", func() any { return new(ProtocolMismatchData) }},
	{"error.unsupported_filesystem.data.json", func() any { return new(UnsupportedFilesystemData) }},
	{"error.store_damaged.data.json", func() any { return new(StoreDamagedData) }},
	{"error.store_permissions.data.json", func() any { return new(StorePermissionsData) }},
	{"error.folder_access_denied.data.json", func() any { return new(FolderAccessDeniedData) }},
	{"error.workspace_paused.data.json", func() any { return new(WorkspacePausedData) }},
	{"error.restore_applying.data.json", func() any { return new(RestoreApplyingData) }},
	{"error.restore_in_progress.data.json", func() any { return new(RestoreInProgressData) }},
	{"error.gc_in_progress.data.json", func() any { return new(GCInProgressData) }},
	{"error.capture_not_running.data.json", func() any { return new(CaptureNotRunningData) }},
}

func TestGoldenFiles(t *testing.T) {
	for _, g := range goldens {
		t.Run(g.file, func(t *testing.T) {
			if err := checkGolden(filepath.Join(goldenDir, g.file), g.value(), goldenAbsent[g.file]...); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A golden file without a Go type would be checked by TypeScript only.
func TestEveryGoldenFileHasAType(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(goldenDir, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk, inTable []string
	for _, p := range paths {
		onDisk = append(onDisk, filepath.Base(p))
	}
	for _, g := range goldens {
		inTable = append(inTable, g.file)
	}
	slices.Sort(onDisk)
	slices.Sort(inTable)
	if !slices.Equal(onDisk, inTable) {
		t.Fatalf("golden files %v, Go table %v", onDisk, inTable)
	}
}

func TestGoldenCheckRejectsUnknownField(t *testing.T) {
	for _, g := range goldens {
		t.Run(g.file, func(t *testing.T) {
			obj := readObject(t, filepath.Join(goldenDir, g.file))
			obj["unknown_field"] = true
			if err := checkGolden(writeTemp(t, obj), g.value(), goldenAbsent[g.file]...); err == nil {
				t.Fatal("check passed with an extra field in the golden file")
			}
		})
	}
}

func TestGoldenCheckRejectsMissingField(t *testing.T) {
	for _, g := range goldens {
		for key := range readObject(t, filepath.Join(goldenDir, g.file)) {
			t.Run(g.file+"/"+key, func(t *testing.T) {
				obj := readObject(t, filepath.Join(goldenDir, g.file))
				delete(obj, key)
				if err := checkGolden(writeTemp(t, obj), g.value(), goldenAbsent[g.file]...); err == nil {
					t.Fatalf("check passed without field %q", key)
				}
			})
		}
	}
}

// The recursion of the field check is tested on local types, which have
// every shape it handles.
type inner struct {
	Name string `json:"name"`
	Note string `json:"note,omitempty"`
}

type outer struct {
	ID      int      `json:"id"`
	Inner   inner    `json:"inner"`
	Ptr     *inner   `json:"ptr"`
	List    []inner  `json:"list"`
	Tags    []string `json:",omitempty"`
	Skipped string   `json:"-"`
}

func TestGoldenCheckNested(t *testing.T) {
	const full = `{"id": 1, "inner": {"name": "a", "note": "b"}, "ptr": {"name": "c", "note": "d"},
		"list": [{"name": "e", "note": "f"}, {"name": "g", "note": "h"}], "Tags": ["x"]}`
	tests := []struct {
		name    string
		golden  string
		wantErr string
		absent  []string
	}{
		{"complete", full, "", nil},
		{"absent field missing", strings.Replace(full, `"name": "g", "note": "h"`, `"name": "g"`, 1), "", []string{"$.list[1].note"}},
		{"absent field present", full, "$.list[1].note: listed as absent", []string{"$.list[1].note"}},
		{"absent only that path", strings.Replace(full, `"name": "e", "note": "f"`, `"name": "e"`, 1), "$.list[0].note", []string{"$.list[1].note"}},
		{"nested unknown field", strings.Replace(full, `"note": "b"`, `"x": 0`, 1), "decode", nil},
		{"nested omitempty missing", strings.Replace(full, `"name": "a", "note": "b"`, `"name": "a"`, 1), "$.inner.note", nil},
		{"pointer field missing", strings.Replace(full, `"name": "c", "note": "d"`, `"name": "c"`, 1), "$.ptr.note", nil},
		{"pointer null", strings.Replace(full, `{"name": "c", "note": "d"}`, `null`, 1), "$.ptr", nil},
		{"second slice element missing", strings.Replace(full, `"name": "g", "note": "h"`, `"name": "g"`, 1), "$.list[1].note", nil},
		{"struct slice empty", strings.Replace(full, `[{"name": "e", "note": "f"}, {"name": "g", "note": "h"}]`, `[]`, 1), "$.list", nil},
		{"tag without name uses Go name", strings.Replace(full, `, "Tags": ["x"]`, ``, 1), "$.Tags", nil},
		{"json:\"-\" field present", strings.Replace(full, `"id": 1`, `"id": 1, "Skipped": "x"`, 1), "decode", nil},
		{"key in other case", strings.Replace(full, `"id"`, `"ID"`, 1), "round trip", nil},
		{"trailing data", full + ` {}`, "trailing", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "golden.json")
			if err := os.WriteFile(path, []byte(tt.golden), 0o600); err != nil {
				t.Fatal(err)
			}
			err := checkGolden(path, new(outer), tt.absent...)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

// StatusChangedParams repeats the fields of WorkspaceStatusResult after
// workspace_id, with the same names, types and tags, and StatusChanged
// copies every one of them.
func TestStatusChangedMatchesStatus(t *testing.T) {
	res, note := reflect.TypeOf(WorkspaceStatusResult{}), reflect.TypeOf(StatusChangedParams{})
	if note.NumField() != res.NumField()+1 || note.Field(0).Tag.Get("json") != "workspace_id" {
		t.Fatalf("StatusChangedParams has %d fields, want workspace_id and the %d of WorkspaceStatusResult", note.NumField(), res.NumField())
	}
	for i := range res.NumField() {
		a, b := res.Field(i), note.Field(i+1)
		if a.Name != b.Name || a.Type != b.Type || a.Tag != b.Tag {
			t.Errorf("field %d: %s %v %q, want %s %v %q", i+1, b.Name, b.Type, b.Tag, a.Name, a.Type, a.Tag)
		}
	}
	var st WorkspaceStatusResult
	data, err := os.ReadFile(filepath.Join(goldenDir, MethodWorkspaceStatus+".result.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	var want StatusChangedParams
	data, err = os.ReadFile(filepath.Join(goldenDir, NotifyStatusChanged+".params.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if got := StatusChanged(want.WorkspaceID, st); !reflect.DeepEqual(got, want) {
		t.Errorf("StatusChanged = %+v, want %+v", got, want)
	}
}

func TestProtocolVersion(t *testing.T) {
	if ProtocolVersion != 1 {
		t.Fatalf("ProtocolVersion = %d, want 1", ProtocolVersion)
	}
}

func TestErrorCodes(t *testing.T) {
	codes := []struct {
		name      string
		got, want int
	}{
		{"CodeParseError", CodeParseError, -32700},
		{"CodeInvalidRequest", CodeInvalidRequest, -32600},
		{"CodeMethodNotFound", CodeMethodNotFound, -32601},
		{"CodeInvalidParams", CodeInvalidParams, -32602},
		{"CodeInternalError", CodeInternalError, -32603},
		{"CodeProtocolMismatch", CodeProtocolMismatch, -32001},
		{"CodeUnsupportedFilesystem", CodeUnsupportedFilesystem, -32004},
		{"CodeStoreDamaged", CodeStoreDamaged, -32005},
		{"CodeWorkspacePaused", CodeWorkspacePaused, -32002},
		{"CodeRestoreApplying", CodeRestoreApplying, -32003},
		{"CodeRestoreInProgress", CodeRestoreInProgress, -32007},
		{"CodeGCInProgress", CodeGCInProgress, -32008},
		{"CodeCaptureNotRunning", CodeCaptureNotRunning, -32009},
	}
	for _, c := range codes {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	// Codes we define ourselves stay in the JSON-RPC server error range.
	for _, code := range []int{CodeProtocolMismatch, CodeUnsupportedFilesystem, CodeStoreDamaged, CodeWorkspacePaused, CodeRestoreApplying, CodeRestoreInProgress, CodeGCInProgress, CodeCaptureNotRunning} {
		if code < -32099 || code > -32000 {
			t.Errorf("custom code %d outside -32099..-32000", code)
		}
	}
}

// checkGolden decodes the golden file at path into v, which must be a
// pointer to a zero value, and fails if the file holds a field v lacks, if
// encoding v again does not give the same JSON, or if v has a JSON field the
// file lacks, but for the field paths of absent, which it must lack.
func checkGolden(path string, v any, absent ...string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON value")
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	var golden, again any
	if err := json.Unmarshal(data, &golden); err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, &again); err != nil {
		return err
	}
	if !reflect.DeepEqual(golden, again) {
		return fmt.Errorf("round trip differs:\ngolden  %s\nencoded %s", bytes.Join(bytes.Fields(data), nil), encoded)
	}
	return coversFields(reflect.TypeOf(v), golden, "$", absent)
}

// coversFields reports the first JSON field of typ that val lacks or holds
// as null. It walks nested structs, pointers and slice elements; maps and
// scalars are leaves. Fields tagged json:"-" and unexported fields are
// skipped. Embedded structs are not used by the protocol and are rejected.
// A field whose path is in absent must be missing instead.
func coversFields(typ reflect.Type, val any, path string, absent []string) error {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Struct:
		obj, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: want an object, got %T", path, val)
		}
		for i := range typ.NumField() {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			if f.Anonymous {
				return fmt.Errorf("%s: embedded field %s is not supported", path, f.Name)
			}
			tag := f.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name
			}
			fieldVal, ok := obj[name]
			if slices.Contains(absent, path+"."+name) {
				if ok {
					return fmt.Errorf("%s.%s: listed as absent but in the golden file", path, name)
				}
				continue
			}
			if !ok || fieldVal == nil {
				return fmt.Errorf("%s.%s: missing or null in the golden file", path, name)
			}
			if err := coversFields(f.Type, fieldVal, path+"."+name, absent); err != nil {
				return err
			}
		}
	case reflect.Slice, reflect.Array:
		if typ.Elem().Kind() == reflect.Uint8 {
			return nil // []byte is a base64 string
		}
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("%s: want an array, got %T", path, val)
		}
		elem := typ.Elem()
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if len(arr) == 0 && elem.Kind() == reflect.Struct {
			return fmt.Errorf("%s: empty array, its element fields are not covered", path)
		}
		for i, e := range arr {
			if err := coversFields(typ.Elem(), e, fmt.Sprintf("%s[%d]", path, i), absent); err != nil {
				return err
			}
		}
	}
	return nil
}

func readObject(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func writeTemp(t *testing.T, obj map[string]any) string {
	t.Helper()
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "golden.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
