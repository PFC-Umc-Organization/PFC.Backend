package deliveries

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"

	"github.com/PFC-Umc-Organization/PFC.Backend/internal/groups"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/actor"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/apperr"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/audit"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/httpapi"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/storage"
)

// ---------------------------------------------------------------------------
// Dublês
// ---------------------------------------------------------------------------

// Simulação
type fakeStore struct {
	Store
	activities map[string]Activity
	saved      []Submission
	removed    []int
	penalties  map[string][]penaltyRecord
	createErr  error

	beforePut func(*fakeStore)
	putErr    error
}

// Listagem
func (f *fakeStore) PenaltiesOfProject(_ context.Context, projectID string) ([]penaltyRecord, error) {
	return f.penalties[projectID], nil
}

// Penalidade
func (f *fakeStore) AddPenalty(_ context.Context, projectID string, r penaltyRecord) error {
	if f.createErr != nil {
		return f.createErr
	}
	if f.penalties == nil {
		f.penalties = map[string][]penaltyRecord{}
	}
	f.penalties[projectID] = append(f.penalties[projectID], r)
	return nil
}

// Perdão
func (f *fakeStore) WaivePenalty(_ context.Context, projectID, penaltyID string, w Waiver) error {
	for i, r := range f.penalties[projectID] {
		if r.ID == penaltyID {
			if r.Waiver != nil {
				return errStale
			}
			f.penalties[projectID][i].Waiver = &w
			return nil
		}
	}
	return f.AddPenalty(context.Background(), projectID, penaltyRecord{ID: penaltyID, Waiver: &w})
}

// Consulta
func (f *fakeStore) GetActivity(_ context.Context, id string) (Activity, bool, error) {
	a, ok := f.activities[id]
	return a, ok, nil
}

// Criação
func (f *fakeStore) CreateActivity(_ context.Context, a Activity) error {
	if f.createErr != nil {
		return f.createErr
	}
	if f.activities == nil {
		f.activities = map[string]Activity{}
	}
	f.activities[a.ID] = a
	return nil
}

// Listagem
func (f *fakeStore) ListActivities(context.Context) ([]Activity, error) {
	out := []Activity{}
	for _, a := range f.activities {
		out = append(out, a)
	}
	return out, nil
}

// Remoção
func (f *fakeStore) RemoveField(_ context.Context, _ string, position int, _ string) error {
	f.removed = append(f.removed, position)
	return nil
}

// Gravação
func (f *fakeStore) PutSubmission(_ context.Context, s Submission, expected *Submission) error {
	if f.beforePut != nil {
		f.beforePut(f)
	}
	if f.putErr != nil {
		return f.putErr
	}
	for i, old := range f.saved {
		if old.ProjectID == s.ProjectID && old.ActivityID == s.ActivityID {
			if expected == nil || old.SubmittedAt != expected.SubmittedAt || old.UpdatedAt != expected.UpdatedAt {
				return errStale
			}
			f.saved[i] = s
			return nil
		}
	}
	if expected != nil {
		return errStale
	}
	f.saved = append(f.saved, s)
	return nil
}

// Listagem
func (f *fakeStore) SubmissionsOfProject(_ context.Context, projectID string) ([]Submission, error) {
	out := []Submission{}
	for _, s := range f.saved {
		if s.ProjectID == projectID {
			out = append(out, s)
		}
	}
	return out, nil
}

// Consulta
func (f *fakeStore) GetSubmission(_ context.Context, projectID, activityID string) (Submission, bool, error) {
	for _, s := range f.saved {
		if s.ProjectID == projectID && s.ActivityID == activityID {
			return s, true, nil
		}
	}
	return Submission{}, false, nil
}

// Validação
func (f *fakeStore) SetValidation(_ context.Context, projectID, activityID string, v Validation) (Submission, error) {
	for i, s := range f.saved {
		if s.ProjectID == projectID && s.ActivityID == activityID {
			f.saved[i].Validation = &v
			return f.saved[i], nil
		}
	}
	return Submission{}, errNotFound
}

// Exclusão
func (f *fakeStore) DeleteSubmission(_ context.Context, projectID, activityID string) (Submission, error) {
	for i, s := range f.saved {
		if s.ProjectID == projectID && s.ActivityID == activityID {
			f.saved = slices.Delete(f.saved, i, i+1)
			return s, nil
		}
	}
	return Submission{}, nil
}

// Simulação
type fakeProjects map[string]groups.Project

// Consulta
func (f fakeProjects) Project(_ context.Context, id string) (groups.Project, bool, error) {
	p, ok := f[id]
	return p, ok, nil
}

// Listagem
func (f fakeProjects) ProjectsOfProgram(context.Context, actor.Actor, string) ([]groups.Project, error) {
	out := []groups.Project{}
	for _, p := range f {
		out = append(out, p)
	}
	return out, nil
}

// Nomes
func (f fakeProjects) NamesOf(_ context.Context, projects []groups.Project) groups.Names {
	out := groups.Names{Students: map[string]string{}, Advisors: map[string]string{}}
	for _, p := range projects {
		for _, rgm := range p.Members {
			out.Students[rgm] = "Aluno " + rgm
		}
		if p.AdvisorID != "" {
			out.Advisors[p.AdvisorID] = "Prof " + p.AdvisorID
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Auxiliares
// ---------------------------------------------------------------------------

// Construção
func newTestService(t *testing.T, store *fakeStore) *Service {
	t.Helper()
	t.Cleanup(audit.SetOutput(io.Discard))
	svc := NewService(store, testProjects, nil, fakeCohorts{
		project: map[string]string{"p1": "t1", "p2": "t1"},
		student: map[string]string{"111": "t1", "222": "t1"},
	})
	svc.now = func() time.Time { return time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC) }
	return svc
}

// Simulação
type fakeCohorts struct{ project, student map[string]string }

// Consulta
func (f fakeCohorts) OfProject(_ context.Context, p groups.Project) (string, error) {
	return f.project[p.ID], nil
}

// Consulta
func (f fakeCohorts) OfStudent(_ context.Context, rgm string) (string, error) {
	return f.student[rgm], nil
}

// Verificação
func (f fakeCohorts) Exists(_ context.Context, id string) (bool, error) {
	return id == "t1" || id == "t2", nil
}

var testProjects = fakeProjects{
	"p1": {ID: "p1", Members: []string{"111"}, AdvisorID: "prof-sub"},
	"p2": {ID: "p2", Members: []string{"222"}},
}

// Mensagem
func message(err error) string {
	if e, ok := apperr.As(err); ok {
		return e.Message
	}
	return ""
}

var tcc = Activity{ID: "a1", Fields: []Field{{ID: "f1", Label: "Arquivo", Type: FieldFile, Required: true}, {ID: "f2", Label: "Repo", Type: FieldLink}}}

// ---------------------------------------------------------------------------
// Atividades
// ---------------------------------------------------------------------------

// Ordenação
func TestListActivitiesByDeadline(t *testing.T) {
	svc := newTestService(t, &fakeStore{activities: map[string]Activity{
		"b": {ID: "b", Deadline: "2026-11-01T10:00"}, "a": {ID: "a", Deadline: "2026-10-01T10:00"}, "c": {ID: "c", Deadline: "2026-12-01T10:00"},
	}})
	activities, _ := svc.ListActivities(context.Background())
	ids := []string{activities[0].ID, activities[1].ID, activities[2].ID}
	if !slices.Equal(ids, []string{"a", "b", "c"}) {
		t.Errorf("order = %v", ids)
	}
}

// Remoção
func TestRemoveField(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{"a1": tcc, "one": {ID: "one", Fields: tcc.Fields[:1]}}}
	svc := newTestService(t, store)
	ctx := context.Background()

	if err := svc.RemoveField(ctx, "a1", "f2"); err != nil || !slices.Equal(store.removed, []int{1}) {
		t.Fatalf("err = %v, removed = %v", err, store.removed)
	}
	if msg := message(svc.RemoveField(ctx, "one", "f1")); msg != msgLastField {
		t.Errorf("last field: %q", msg)
	}
	if msg := message(svc.RemoveField(ctx, "a1", "zz")); msg != msgFieldNotFound {
		t.Errorf("unknown field: %q", msg)
	}
	if msg := message(svc.RemoveField(ctx, "zz", "f1")); msg != msgActivityNotFound {
		t.Errorf("unknown activity: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// Entregas
// ---------------------------------------------------------------------------

// Envio
func TestSubmit(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{"a1": tcc}}
	svc := newTestService(t, store)
	ctx := context.Background()
	member := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}

	sub, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": " tema.pdf "}})
	if err != nil || sub.SubmittedBy != "Ana" || sub.SubmittedAt != "2026-10-16T12:00:00Z" || sub.Answers["f1"] != "tema.pdf" || len(store.saved) != 1 {
		t.Fatalf("sub = %+v, err = %v", sub, err)
	}

	cases := map[string]struct {
		who      actor.Actor
		project  string
		activity string
		answers  map[string]string
		want     string
	}{
		"advisor":          {actor.Actor{Role: actor.RoleAdvisor, Email: "111@alunos.umc.br"}, "p1", "a1", nil, msgMembersOnly},
		"outsider":         {actor.Actor{Email: "222@alunos.umc.br"}, "p1", "a1", nil, msgMembersOnly},
		"missing project":  {member, "p9", "a1", nil, msgProjectNotFound},
		"missing activity": {member, "p1", "a9", nil, msgActivityNotFound},
		"required missing": {member, "p1", "a1", map[string]string{}, `O campo "Arquivo" é obrigatório.`},
	}
	for name, c := range cases {
		_, err := svc.Submit(ctx, c.who, c.project, c.activity, SubmissionInput{Answers: c.answers})
		if message(err) != c.want {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(store.saved) != 1 {
		t.Errorf("refusals must not save: %d saved", len(store.saved))
	}
}

// Prazo
func TestDeadline(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{
		"open":   {ID: "open", Deadline: "2026-10-16T09:30", Fields: tcc.Fields},
		"closed": {ID: "closed", Deadline: "2026-10-16T08:59", Fields: tcc.Fields},
	}}
	svc := newTestService(t, store)
	ctx := context.Background()
	ana := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}
	bia := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Bia"}
	file := func(name string) SubmissionInput { return SubmissionInput{Answers: map[string]string{"f1": name}} }

	if _, err := svc.Submit(ctx, ana, "p1", "open", file("v1.pdf")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "closed", file("v1.pdf")); message(err) != msgDeadlinePassed {
		t.Errorf("first submission after the deadline: %v", err)
	}

	svc.now = func() time.Time { return time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC) }
	sub, err := svc.Submit(ctx, bia, "p1", "open", file("v2.docx"))
	if err != nil || sub.SubmittedAt != "2026-10-16T12:00:00Z" || sub.SubmittedBy != "Ana" ||
		sub.UpdatedAt != "2026-10-20T12:00:00Z" || sub.UpdatedBy != "Bia" || sub.Answers["f1"] != "v2.docx" {
		t.Fatalf("editing after the deadline: %+v, %v", sub, err)
	}

	if err := svc.RemoveSubmission(ctx, actor.Actor{Role: actor.RoleAdmin}, "p1", "open"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "open", file("v3.pdf")); message(err) != msgDeadlinePassed {
		t.Errorf("handed back after the deadline: %v", err)
	}
	if len(store.saved) != 0 {
		t.Errorf("saved = %+v", store.saved)
	}
}

// ---------------------------------------------------------------------------
// Atividades
// ---------------------------------------------------------------------------

// Permissão
func TestWritesAreStaffOnly(t *testing.T) {
	r := httpapi.NewRouter()
	Routes(r, newTestService(t, &fakeStore{}))
	for _, route := range [][2]string{
		{"POST", "/atividades"},
		{"PUT", "/atividades/a1"},
		{"DELETE", "/atividades/a1"},
		{"POST", "/atividades/a1/campos"},
		{"DELETE", "/atividades/a1/campos/f1"},
		{"GET", "/atividades/a1/entregas"},
		{"DELETE", "/projetos/p1/entregas/a1"},
	} {
		resp, _ := r.Lambda(context.Background(), events.APIGatewayProxyRequest{HTTPMethod: route[0], Path: route[1],
			RequestContext: events.APIGatewayProxyRequestContext{Authorizer: map[string]any{"claims": map[string]any{"sub": "s1", "custom:perfil": "ALUNO"}}}})
		if resp.StatusCode != 403 {
			t.Errorf("%s %s: student got %d", route[0], route[1], resp.StatusCode)
		}
	}
}

// Permissão
func TestActivitiesAreCoordinationOnly(t *testing.T) {
	r := httpapi.NewRouter()
	Routes(r, newTestService(t, &fakeStore{}))
	for _, route := range [][2]string{
		{"POST", "/atividades"},
		{"PUT", "/atividades/a1"},
		{"DELETE", "/atividades/a1"},
		{"POST", "/atividades/a1/campos"},
		{"DELETE", "/atividades/a1/campos/f1"},
	} {
		resp, _ := r.Lambda(context.Background(), events.APIGatewayProxyRequest{HTTPMethod: route[0], Path: route[1],
			RequestContext: events.APIGatewayProxyRequestContext{Authorizer: map[string]any{"claims": map[string]any{"sub": "s1", "custom:perfil": "ORIENTADOR"}}}})
		if resp.StatusCode != 403 {
			t.Errorf("%s %s: advisor got %d", route[0], route[1], resp.StatusCode)
		}
	}
}

// ---------------------------------------------------------------------------
// Validação
// ---------------------------------------------------------------------------

// Validação
func TestValidate(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{"a1": tcc}}
	svc := newTestService(t, store)
	ctx := context.Background()
	member := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}
	advisor := actor.Actor{Role: actor.RoleAdvisor, Sub: "prof-sub", Name: "Prof. Bia"}
	ok := ValidationInput{Status: Validated}

	if _, err := svc.Validate(ctx, advisor, "p1", "a1", ok); kind(err) != apperr.KindNotFound {
		t.Errorf("no submission yet: %v", err)
	}
	if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": "tema.pdf"}}); err != nil {
		t.Fatal(err)
	}
	for name, who := range map[string]actor.Actor{
		"admin":         {Role: actor.RoleAdmin, Sub: "coord"},
		"other advisor": {Role: actor.RoleAdvisor, Sub: "outro"},
		"member":        member,
	} {
		if _, err := svc.Validate(ctx, who, "p1", "a1", ok); message(err) != msgAdvisorValidates {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]ValidationInput{
		"no status":            {},
		"unknown status":       {Status: "TALVEZ"},
		"not validated, blank": {Status: NotValidated, Comment: "  "},
		"comment too long":     {Status: Validated, Comment: strings.Repeat("a", maxCommentLen+1)},
	} {
		if _, err := svc.Validate(ctx, advisor, "p1", "a1", in); kind(err) != apperr.KindInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}

	sub, err := svc.Validate(ctx, advisor, "p1", "a1", ValidationInput{Status: NotValidated, Comment: " Falta o resumo. "})
	if err != nil || sub.Validation == nil || sub.Validation.Status != NotValidated || sub.Validation.Comment != "Falta o resumo." ||
		sub.Validation.By != "prof-sub" || sub.Validation.ByName != "Prof. Bia" || sub.Validation.At != "2026-10-16T12:00:00Z" {
		t.Fatalf("validation = %+v, err = %v", sub.Validation, err)
	}
	sub, err = svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": "tema-v2.pdf"}})
	if err != nil || sub.Validation != nil || store.saved[0].Validation != nil {
		t.Fatalf("editing must drop the validation: %+v, %v", store.saved[0], err)
	}
}

// ---------------------------------------------------------------------------
// Entregas
// ---------------------------------------------------------------------------

// Envio
func TestSubmissionsOfProgram(t *testing.T) {
	store := &fakeStore{saved: []Submission{{ActivityID: "a1", ProjectID: "p1"}, {ActivityID: "a1", ProjectID: "p2"}, {ActivityID: "a2", ProjectID: "p1"}}}
	got, err := newTestService(t, store).SubmissionsOfProgram(context.Background(), actor.Actor{Role: actor.RoleAdmin}, "prog")
	if err != nil || len(got) != 3 {
		t.Fatalf("submissions = %+v, err = %v", got, err)
	}
	got, err = newTestService(t, &fakeStore{}).SubmissionsOfProgram(context.Background(), actor.Actor{Role: actor.RoleAdmin}, "prog")
	if err != nil || got == nil {
		t.Fatalf("empty program = %#v, err = %v; want [] so the JSON is not null", got, err)
	}
}

// Permissão
func TestRemoveSubmissionNeedsReviewer(t *testing.T) {
	svc := newTestService(t, &fakeStore{})
	ctx := context.Background()
	for name, c := range map[string]struct {
		who  actor.Actor
		kind apperr.Kind
	}{
		"admin":         {actor.Actor{Role: actor.RoleAdmin}, 0},
		"own advisor":   {actor.Actor{Role: actor.RoleAdvisor, Sub: "prof-sub"}, 0},
		"other advisor": {actor.Actor{Role: actor.RoleAdvisor, Sub: "outro"}, apperr.KindForbidden},
	} {
		err := svc.RemoveSubmission(ctx, c.who, "p1", "a1")
		var kind apperr.Kind
		if e, ok := apperr.As(err); ok {
			kind = e.Kind
		}
		if kind != c.kind {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if err := svc.RemoveSubmission(ctx, actor.Actor{Role: actor.RoleAdmin}, "missing", "a1"); message(err) != msgProjectNotFound {
		t.Errorf("missing project: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Arquivos
// ---------------------------------------------------------------------------

// Simulação
type fakeFiles struct {
	sizes   map[string]int64
	deleted []string
	folders []string

	calls     int
	deleteErr error
}

// Assinatura
func (f *fakeFiles) PresignUpload(_ context.Context, key, contentType string, maxBytes int64, _ time.Duration) (storage.Upload, error) {
	return storage.Upload{URL: "https://bucket", Fields: map[string]string{"key": key, "Content-Type": contentType}}, nil
}

// Assinatura
func (f *fakeFiles) PresignDownload(_ context.Context, key, name string, _ time.Duration) (string, error) {
	return "https://bucket/" + key + "?nome=" + name, nil
}

// Consulta
func (f *fakeFiles) Size(_ context.Context, key string) (int64, bool, error) {
	n, ok := f.sizes[key]
	return n, ok, nil
}

// Exclusão
func (f *fakeFiles) DeleteKeys(_ context.Context, keys []string) error {
	f.calls++
	f.deleted = append(f.deleted, keys...)
	return f.deleteErr
}

// Exclusão
func (f *fakeFiles) DeletePrefix(_ context.Context, prefix string) error {
	f.folders = append(f.folders, prefix)
	return nil
}

// Upload
func TestFiles(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{"a1": tcc}}
	files := &fakeFiles{sizes: map[string]int64{}}
	svc := newTestService(t, store)
	svc.files = files
	svc.newID = func() string { return "u1" }
	ctx := context.Background()
	member := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br"}

	ticket, err := svc.RequestUpload(ctx, member, "p1", "a1", UploadRequest{FieldID: "f1", Name: "Monografia Final.PDF", Size: 1 << 20})
	if err != nil || ticket.Key != "entregas/p1/a1/f1/u1/Monografia Final.PDF" || ticket.Fields["Content-Type"] != "application/pdf" {
		t.Fatalf("ticket = %+v, err = %v", ticket, err)
	}
	for name, in := range map[string]UploadRequest{
		"too big":    {FieldID: "f1", Name: "a.pdf", Size: storage.MaxBytes + 1},
		"empty":      {FieldID: "f1", Name: "a.pdf"},
		"executable": {FieldID: "f1", Name: "a.exe", Size: 10},
		"link field": {FieldID: "f2", Name: "a.pdf", Size: 10},
	} {
		if _, err := svc.RequestUpload(ctx, member, "p1", "a1", in); kind(err) != apperr.KindInvalid {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := svc.RequestUpload(ctx, actor.Actor{Role: actor.RoleStudent, Email: "222@alunos.umc.br"}, "p1", "a1",
		UploadRequest{FieldID: "f1", Name: "a.pdf", Size: 10}); kind(err) != apperr.KindForbidden {
		t.Errorf("outsider: %v", err)
	}

	if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": ticket.Key}}); message(err) != `O arquivo do campo "Arquivo" não foi recebido. Envie-o novamente.` {
		t.Errorf("file not uploaded: %v", err)
	}
	for _, forged := range []string{"monografia.pdf", "entregas/p2/a1/f1/x/a.pdf"} {
		if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": forged}}); kind(err) != apperr.KindInvalid {
			t.Errorf("%q accepted: %v", forged, err)
		}
	}
	files.sizes[ticket.Key] = 1 << 20
	if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": ticket.Key}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": ticket.Key, "f2": "https://exemplo.com.br"}}); err != nil || len(files.deleted) != 0 {
		t.Fatalf("resubmitting the same file: %v, deleted %v", err, files.deleted)
	}

	d, err := svc.DownloadFile(ctx, actor.Actor{Role: actor.RoleAdvisor, Sub: "prof-sub"}, "p1", "a1", "f1")
	if err != nil || d.Name != "Monografia Final.PDF" {
		t.Fatalf("download = %+v, %v", d, err)
	}
	if _, err := svc.DownloadFile(ctx, actor.Actor{Role: actor.RoleAdvisor, Sub: "outro"}, "p1", "a1", "f1"); kind(err) != apperr.KindForbidden {
		t.Errorf("other advisor downloading: %v", err)
	}
	if _, err := svc.DownloadFile(ctx, member, "p1", "a1", "f2"); kind(err) != apperr.KindNotFound {
		t.Errorf("link field download: %v", err)
	}

	second := "entregas/p1/a1/f1/u2/v2.docx"
	files.sizes[second] = 10
	if _, err := svc.Submit(ctx, member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": second}}); err != nil ||
		!slices.Equal(files.deleted, []string{ticket.Key}) {
		t.Fatalf("replacing the file: %v, deleted %v", err, files.deleted)
	}
	if err := svc.RemoveSubmission(ctx, actor.Actor{Role: actor.RoleAdmin}, "p1", "a1"); err != nil ||
		!slices.Equal(files.deleted, []string{ticket.Key, second}) {
		t.Fatalf("removing the submission: %v, deleted %v", err, files.deleted)
	}
}

// Fallback
func TestWithoutStorage(t *testing.T) {
	store := &fakeStore{activities: map[string]Activity{"a1": tcc}}
	svc := newTestService(t, store)
	member := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br"}
	if _, err := svc.RequestUpload(context.Background(), member, "p1", "a1", UploadRequest{FieldID: "f1", Name: "a.pdf", Size: 1}); kind(err) != apperr.KindUnavailable {
		t.Errorf("upload without bucket: %v", err)
	}
	if _, err := svc.Submit(context.Background(), member, "p1", "a1", SubmissionInput{Answers: map[string]string{"f1": "monografia.pdf"}}); err != nil {
		t.Errorf("a bare name must still work without a bucket: %v", err)
	}
}

// Classificação
func kind(err error) apperr.Kind {
	if e, ok := apperr.As(err); ok {
		return e.Kind
	}
	return 0
}

// ---------------------------------------------------------------------------
// Entregas
// ---------------------------------------------------------------------------

// Ordem
func TestSubmitOrder(t *testing.T) {
	fields := tcc.Fields
	store := &fakeStore{activities: map[string]Activity{
		"overdue": {ID: "overdue", Title: "Vencida", Deadline: "2026-10-10T23:59", Fields: fields},
		"first":   {ID: "first", Title: "Primeira", Deadline: "2026-10-20T23:59", Fields: fields},
		"second":  {ID: "second", Title: "Segunda", Deadline: "2026-11-20T23:59", Fields: fields},
		"third":   {ID: "third", Title: "Terceira", Deadline: "2026-12-20T23:59", Fields: fields},
	}}
	svc := newTestService(t, store)
	ctx := context.Background()
	ana := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}
	file := SubmissionInput{Answers: map[string]string{"f1": "v1.pdf"}}

	if _, err := svc.Submit(ctx, ana, "p1", "second", file); message(err) != msgBlockedBy("Primeira") {
		t.Fatalf("second before first: err = %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "third", file); message(err) != msgBlockedBy("Primeira") {
		t.Fatalf("third before first: err = %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "first", file); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "third", file); message(err) != msgBlockedBy("Segunda") {
		t.Fatalf("third before second: err = %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "second", file); err != nil {
		t.Fatalf("second: %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "third", file); err != nil {
		t.Fatalf("third: %v", err)
	}

	if _, err := svc.Submit(ctx, ana, "p1", "first", file); err != nil {
		t.Fatalf("editing first: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Atividades
// ---------------------------------------------------------------------------

// Filtro
func TestActivitiesByCohort(t *testing.T) {
	fields := tcc.Fields
	store := &fakeStore{activities: map[string]Activity{
		"old":   {ID: "old", Title: "Antiga", Deadline: "2026-12-01T10:00", Fields: fields},
		"mine":  {ID: "mine", Title: "Da turma", Deadline: "2026-12-02T10:00", Fields: fields, CohortID: "t1"},
		"other": {ID: "other", Title: "Da outra", Deadline: "2026-12-03T10:00", Fields: fields, CohortID: "t2"},
	}}
	svc := newTestService(t, store)
	ctx := context.Background()
	ana := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}
	admin := actor.Actor{Role: actor.RoleAdmin}
	ids := func(list []Activity) []string {
		out := []string{}
		for _, a := range list {
			out = append(out, a.ID)
		}
		slices.Sort(out)
		return out
	}

	mineAndOld, err := svc.ListActivitiesFor(ctx, ana)
	if err != nil || !slices.Equal(ids(mineAndOld), []string{"mine", "old"}) {
		t.Fatalf("student sees %v, err = %v", ids(mineAndOld), err)
	}
	all, err := svc.ListActivitiesFor(ctx, admin)
	if err != nil || len(all) != 3 {
		t.Fatalf("staff sees %v, err = %v", ids(all), err)
	}

	file := SubmissionInput{Answers: map[string]string{"f1": "v1.pdf"}}
	if _, err := svc.Submit(ctx, ana, "p1", "other", file); message(err) != msgActivityNotFound {
		t.Errorf("submitting another cohort's activity: err = %v", err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "mine", file); message(err) != msgBlockedBy("Antiga") {
		t.Errorf("an old activity that applies to all still holds the order back: err = %v", err)
	}

	in := ActivityInput{Title: "Nova", Deadline: "2026-12-10T10:00", CohortID: "t9"}
	if _, err := svc.CreateActivity(ctx, in); message(err) != msgCohortNotFound {
		t.Errorf("unknown cohort: err = %v", err)
	}
	in.CohortID = "t2"
	created, err := svc.CreateActivity(ctx, in)
	if err != nil || created.CohortID != "t2" {
		t.Errorf("created = %+v, err = %v", created, err)
	}
}

// ---------------------------------------------------------------------------
// Penalidades
// ---------------------------------------------------------------------------

// Isolamento
func TestOrderAndPenaltiesIgnoreOtherCohorts(t *testing.T) {
	fields := tcc.Fields
	store := &fakeStore{activities: map[string]Activity{

		"elsewhere": {ID: "elsewhere", Title: "Da outra", Deadline: "2026-10-18T10:00", Fields: fields, CohortID: "t2"},

		"missed": {ID: "missed", Title: "Perdida", Deadline: "2026-10-01T10:00", Fields: fields, CohortID: "t2"},
		"mine":   {ID: "mine", Title: "Da turma", Deadline: "2026-10-20T10:00", Fields: fields, CohortID: "t1"},
	}}
	svc := newTestService(t, store)
	ctx := context.Background()
	ana := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}

	penalties, err := svc.PenaltiesOfProject(ctx, ana, "p1")
	if err != nil || penalties.Active != 0 || len(penalties.Items) != 0 {
		t.Fatalf("penalties = %+v, err = %v", penalties, err)
	}
	if _, err := svc.Submit(ctx, ana, "p1", "mine", SubmissionInput{Answers: map[string]string{"f1": "v1.pdf"}}); err != nil {
		t.Fatalf("submit: %v", err)
	}
}

// Conflito
func TestDuplicateIDsAreConflicts(t *testing.T) {
	svc := newTestService(t, &fakeStore{createErr: errDuplicate, activities: map[string]Activity{"a1": tcc}})
	ctx := context.Background()
	in := ActivityInput{Title: "Nova", Deadline: "2026-12-10T10:00", Fields: []FieldInput{{Label: "Link", Type: FieldLink}}}
	_, err := svc.CreateActivity(ctx, in)
	if e, ok := apperr.As(err); !ok || e.Kind != apperr.KindConflict {
		t.Errorf("create activity: err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Concorrência
// ---------------------------------------------------------------------------

// Concorrência
func TestSubmitConcurrency(t *testing.T) {
	member := actor.Actor{Role: actor.RoleStudent, Email: "111@alunos.umc.br", Name: "Ana"}
	in := SubmissionInput{Answers: map[string]string{"f1": "tema.pdf"}}
	ctx := context.Background()
	conflict := func(t *testing.T, err error) {
		t.Helper()
		if e, ok := apperr.As(err); !ok || e.Kind != apperr.KindConflict || e.Message != msgSubmissionChanged {
			t.Fatalf("err = %v", err)
		}
	}

	t.Run("two first submissions", func(t *testing.T) {
		store := &fakeStore{activities: map[string]Activity{"a1": tcc}}
		store.beforePut = func(f *fakeStore) {
			f.beforePut = nil
			f.saved = append(f.saved, Submission{ProjectID: "p1", ActivityID: "a1", SubmittedAt: "x", SubmittedBy: "Bia"})
		}
		_, err := newTestService(t, store).Submit(ctx, member, "p1", "a1", in)
		conflict(t, err)
		if len(store.saved) != 1 || store.saved[0].SubmittedBy != "Bia" {
			t.Errorf("the first writer must stay: %+v", store.saved)
		}
	})

	t.Run("edit over a newer edit", func(t *testing.T) {
		store := &fakeStore{activities: map[string]Activity{"a1": tcc},
			saved: []Submission{{ProjectID: "p1", ActivityID: "a1", SubmittedAt: "t0", SubmittedBy: "Ana"}}}
		store.beforePut = func(f *fakeStore) { f.saved[0].UpdatedAt = "t1" }
		_, err := newTestService(t, store).Submit(ctx, member, "p1", "a1", in)
		conflict(t, err)
	})

	t.Run("project deleted meanwhile", func(t *testing.T) {
		store := &fakeStore{activities: map[string]Activity{"a1": tcc}, putErr: errNotFound}
		_, err := newTestService(t, store).Submit(ctx, member, "p1", "a1", in)
		if message(err) != msgProjectNotFound {
			t.Fatalf("err = %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Arquivos
// ---------------------------------------------------------------------------

// Exclusão
func TestDeleteFilesBatchedAndBestEffort(t *testing.T) {
	files := &fakeFiles{sizes: map[string]int64{}, deleteErr: errors.New("s3 down")}
	svc := newTestService(t, &fakeStore{})
	svc.files = files

	svc.deleteFiles(context.Background(), []string{"a", "b", "c"})
	if files.calls != 1 || !slices.Equal(files.deleted, []string{"a", "b", "c"}) {
		t.Fatalf("calls %d, deleted %v: want one batch", files.calls, files.deleted)
	}
	svc.deleteFiles(context.Background(), nil)
	if files.calls != 1 {
		t.Fatal("no keys must not call storage")
	}
}
