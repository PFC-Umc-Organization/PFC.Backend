package groups

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/actor"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/apperr"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/audit"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/dynamo"
	"github.com/PFC-Umc-Organization/PFC.Backend/internal/platform/parallel"
)

// ---------------------------------------------------------------------------
// Serviço
// ---------------------------------------------------------------------------

// Serviço
type Service struct {
	store    Store
	academic Academic
	accounts Accounts
	newID    func() string
	now      func() time.Time

	notify func(context.Context, Invitation)

	deleted []func(ctx context.Context, projectID string)
}

// Construção
func NewService(store Store, academic Academic, accounts Accounts) *Service {
	return &Service{
		store:    store,
		academic: academic,
		accounts: accounts,
		newID:    uuid.NewString,
		now:      time.Now,
		notify: func(ctx context.Context, inv Invitation) {
			slog.InfoContext(ctx, "invitation created", "rgm", inv.RGM, "project", inv.ProjectID, "invitedBy", inv.InvitedBy)
		},
	}
}

// ---------------------------------------------------------------------------
// Auditoria
// ---------------------------------------------------------------------------

// Auditoria
func projectResource(id string) *audit.Resource { return &audit.Resource{Type: "projeto", ID: id} }

// Resultado
func failure(ctx context.Context, action, reason string, resource *audit.Resource, details map[string]any) {
	audit.Record(ctx, audit.Event{Action: action, Result: audit.Failure, Reason: reason, Resource: resource, Details: details})
}

// Resultado
func success(ctx context.Context, action string, resource *audit.Resource, details map[string]any) {
	audit.Record(ctx, audit.Event{Action: action, Result: audit.Success, Resource: resource, Details: details})
}

// Tradução
func writeError(err error) error {
	if errors.Is(err, errNotFound) {
		return apperr.NotFound(msgProjectNotFound)
	}
	return apperr.Internal("Não foi possível salvar. Tente novamente em instantes.", err)
}

// ---------------------------------------------------------------------------
// Projetos
// ---------------------------------------------------------------------------

// Consulta
func (s *Service) Project(ctx context.Context, id string) (Project, bool, error) {
	return s.store.GetProject(ctx, id)
}

// Carregamento
func (s *Service) load(ctx context.Context, id string) (Project, error) {
	p, found, err := s.store.GetProject(ctx, id)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível carregar o projeto. Tente novamente em instantes.", err)
	}
	if !found {
		return Project{}, apperr.NotFound(msgProjectNotFound)
	}
	return p, nil
}

// Criação
func (s *Service) CreateProject(ctx context.Context, programID string, in ProjectInput) (Project, error) {
	exists, err := s.academic.ProgramExists(ctx, programID)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar o programa. Tente novamente em instantes.", err)
	}
	if !exists {
		return Project{}, apperr.NotFound(msgProgramNotFound)
	}
	in = in.normalized()
	if msg := in.validate(); msg != "" {
		return Project{}, apperr.Invalid(msg)
	}
	p := Project{ID: s.newID(), Name: in.Name, Description: in.Description, ProgramID: programID, Members: []string{}}
	if err := s.store.CreateProject(ctx, p); err != nil {
		return Project{}, apperr.Internal("Não foi possível criar o projeto. Tente novamente em instantes.", err)
	}
	success(ctx, "projeto.criado", projectResource(p.ID), map[string]any{"programaId": programID, "nome": p.Name})
	return p, nil
}

// Listagem
func (s *Service) ProjectsOfProgram(ctx context.Context, viewer actor.Actor, programID string) ([]Project, error) {
	if dynamo.EmptyScope(programID) {
		return []Project{}, nil
	}
	projects, err := s.store.ProjectsOfProgram(ctx, programID)
	if err != nil {
		return nil, apperr.Internal("Não foi possível carregar os projetos. Tente novamente em instantes.", err)
	}
	if viewer.HasRole(actor.RoleAdmin) {
		return projects, nil
	}
	return slices.DeleteFunc(projects, func(p Project) bool { return !Advises(viewer, p) }), nil
}

// Consulta
func (s *Service) MembersAdvisedBy(ctx context.Context, advisorSub string) ([]string, error) {
	if advisorSub == "" {
		return []string{}, nil
	}
	programs, err := s.academic.ProgramIDs(ctx)
	if err != nil {
		return nil, err
	}
	perProgram, err := parallel.Map(ctx, programs, func(ctx context.Context, id string) ([]Project, error) { return s.store.ProjectsOfProgram(ctx, id) })
	if err != nil {
		return nil, err
	}
	members := []string{}
	for _, p := range slices.Concat(perProgram...) {
		if p.AdvisorID == advisorSub {
			members = append(members, p.Members...)
		}
	}
	return members, nil
}

// Consulta
func (s *Service) Detail(ctx context.Context, viewer actor.Actor, id string) (Detail, error) {
	p, err := s.load(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	if !CanView(viewer, p) {
		return Detail{}, apperr.Forbidden(msgMembersAndStaffOnly)
	}
	return s.detail(ctx, p), nil
}

// Montagem
func (s *Service) detail(ctx context.Context, p Project) Detail {
	d := Detail{Project: p, Members: make([]Member, 0, len(p.Members))}
	var names map[string]string
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		var err error
		if names, err = s.accounts.StudentNames(ctx, p.Members); err != nil {
			slog.WarnContext(ctx, "member names not loaded", "project", p.ID, "error", err)
		}
	}()
	go func() {
		defer wg.Done()
		if p.AdvisorID == "" {
			return
		}
		d.Advisor = &Advisor{ID: p.AdvisorID}
		name, _, err := s.accounts.AdvisorName(ctx, p.AdvisorID)
		if err != nil {
			slog.WarnContext(ctx, "advisor name not loaded", "project", p.ID, "error", err)
		}
		d.Advisor.Name = name
	}()
	go func() {
		defer wg.Done()
		var err error
		if d.Cohort, err = s.cohortOfProgram(ctx, p.ProgramID); err != nil {
			slog.WarnContext(ctx, "cohort not loaded", "project", p.ID, "error", err)
		}
	}()
	wg.Wait()
	for _, rgm := range p.Members {
		m := Member{RGM: rgm}
		if name, ok := names[rgm]; ok {
			m.Name = &name
		}
		d.Members = append(d.Members, m)
	}
	return d
}

// Nomes
func (s *Service) NamesOf(ctx context.Context, projects []Project) Names {
	out := Names{Students: map[string]string{}, Advisors: map[string]string{}}
	var rgms, advisorIDs []string
	for _, p := range projects {
		rgms = append(rgms, p.Members...)
		if p.AdvisorID != "" && !slices.Contains(advisorIDs, p.AdvisorID) {
			advisorIDs = append(advisorIDs, p.AdvisorID)
		}
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if len(rgms) == 0 {
			return
		}
		names, err := s.accounts.StudentNames(ctx, rgms)
		if err != nil {
			slog.WarnContext(ctx, "member names not loaded", "error", err)
			return
		}
		out.Students = names
	}()
	go func() {
		defer wg.Done()
		names, err := parallel.Map(ctx, advisorIDs, func(ctx context.Context, id string) (string, error) {
			name, _, err := s.accounts.AdvisorName(ctx, id)
			return name, err
		})
		if err != nil {
			slog.WarnContext(ctx, "advisor names not loaded", "error", err)
			return
		}
		for i, id := range advisorIDs {
			if names[i] != "" {
				out.Advisors[id] = names[i]
			}
		}
	}()
	wg.Wait()
	return out
}

// Equivalência
func (s *Service) sameClass(ctx context.Context, a, b string) (bool, error) {
	if a == "" || b == "" {
		return false, nil
	}
	if a == b {
		return true, nil
	}
	ca, err := s.cohort(ctx, a)
	if err != nil || ca == nil {
		return false, err
	}
	cb, err := s.cohort(ctx, b)
	if err != nil || cb == nil {
		return false, err
	}
	return ca.CourseID != "" && ca.CourseID == cb.CourseID && ca.Term == cb.Term, nil
}

// Elegibilidade
func (s *Service) eligible(ctx context.Context, cohort string, hasProgram bool, programID, projectProgramID string) (bool, error) {
	if cohort == "" || !hasProgram {
		return false, nil
	}
	if programID == projectProgramID {
		return true, nil
	}
	groupCohort, found, err := s.academic.CohortOfProgram(ctx, projectProgramID)
	if err != nil || !found {
		return false, err
	}
	return s.sameClass(ctx, cohort, groupCohort)
}

// Consulta
func (s *Service) cohortOfProgram(ctx context.Context, programID string) (*Cohort, error) {
	cohortID, found, err := s.academic.CohortOfProgram(ctx, programID)
	if err != nil || !found {
		return nil, err
	}
	return s.cohort(ctx, cohortID)
}

// Consulta
func (s *Service) cohort(ctx context.Context, id string) (*Cohort, error) {
	c, found, err := s.academic.Cohort(ctx, id)
	if err != nil || !found {
		return nil, err
	}
	return &c, nil
}

// Consulta
func (s *Service) MyPFC(ctx context.Context, student actor.Actor) (MyPFC, error) {
	rgm := student.RGM()
	p, found, err := s.store.ProjectOfMember(ctx, rgm)
	if err != nil {
		return MyPFC{}, apperr.Internal("Não foi possível carregar o seu projeto. Tente novamente em instantes.", err)
	}
	if found {
		d := s.detail(ctx, p)
		return MyPFC{Cohort: d.Cohort, ProgramID: p.ProgramID, Group: &d}, nil
	}
	cohortID, err := s.academic.CohortOf(ctx, rgm)
	if err != nil {
		return MyPFC{}, apperr.Internal("Não foi possível validar a sua matrícula. Tente novamente em instantes.", err)
	}
	if cohortID == "" {
		return MyPFC{}, nil
	}
	cohort, err := s.cohort(ctx, cohortID)
	if err != nil {
		return MyPFC{}, apperr.Internal("Não foi possível carregar a sua turma. Tente novamente em instantes.", err)
	}
	programID, _, err := s.academic.ProgramOfCohort(ctx, cohortID)
	if err != nil {
		return MyPFC{}, apperr.Internal("Não foi possível carregar a sua turma. Tente novamente em instantes.", err)
	}
	return MyPFC{Cohort: cohort, ProgramID: programID}, nil
}

// Atualização
func (s *Service) UpdateProject(ctx context.Context, who actor.Actor, id string, in ProjectInput) error {
	p, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	if !who.HasRole(actor.RoleAdmin) && !IsMember(who, p) {
		failure(ctx, "projeto.atualizado", msgMembersOnlyUpdate, projectResource(id), nil)
		return apperr.Forbidden(msgMembersOnlyUpdate)
	}
	in = in.normalized()
	if msg := in.validate(); msg != "" {
		return apperr.Invalid(msg)
	}
	if err := s.store.UpdateDetails(ctx, id, in.Name, in.Description); err != nil {
		return writeError(err)
	}
	success(ctx, "projeto.atualizado", projectResource(id), map[string]any{"nome": in.Name})
	return nil
}

// Exclusão
func (s *Service) DeleteProject(ctx context.Context, id string) error {
	switch err := s.store.DeleteProject(ctx, id); {
	case errors.Is(err, errNotFound):
		return apperr.NotFound(msgProjectNotFound)
	case errors.Is(err, errStale):
		return apperr.Conflict(msgGroupChanged)
	case err != nil:
		return apperr.Internal("Não foi possível excluir o projeto. Tente novamente em instantes.", err)
	}
	success(ctx, "projeto.removido", projectResource(id), nil)
	for _, f := range s.deleted {
		f(ctx, id)
	}
	return nil
}

// Gancho
func (s *Service) OnProjectDeleted(f func(ctx context.Context, projectID string)) {
	s.deleted = append(s.deleted, f)
}

// ---------------------------------------------------------------------------
// Orientador
// ---------------------------------------------------------------------------

// Vinculação
func (s *Service) AssignAdvisor(ctx context.Context, id string, in AdvisorInput) error {
	if in.AdvisorID == "" {
		return apperr.Invalid(msgAdvisorRequired)
	}
	exists, err := s.accounts.AdvisorExists(ctx, in.AdvisorID)
	if err != nil {
		return apperr.Internal("Não foi possível validar o orientador. Tente novamente em instantes.", err)
	}
	if !exists {
		failure(ctx, "projeto.orientador_associado", "orientadorId não corresponde a uma conta de orientador", projectResource(id), nil)
		return apperr.NotFound(msgAdvisorNotFound)
	}
	if err := s.store.SetAdvisor(ctx, id, in.AdvisorID); err != nil {
		return writeError(err)
	}
	success(ctx, "projeto.orientador_associado", projectResource(id), map[string]any{"orientadorId": in.AdvisorID})
	return nil
}

// Desvinculação
func (s *Service) RemoveAdvisor(ctx context.Context, id string) error {
	if err := s.store.ClearAdvisor(ctx, id); err != nil {
		return writeError(err)
	}
	success(ctx, "projeto.orientador_removido", projectResource(id), nil)
	return nil
}

// ---------------------------------------------------------------------------
// Status
// ---------------------------------------------------------------------------

// Definição
func (s *Service) SetStatus(ctx context.Context, id string, in StatusInput) error {
	in = in.normalized()
	if msg := in.validate(); msg != "" {
		return apperr.Invalid(msg)
	}
	if err := s.store.SetStatus(ctx, id, in.Status, in.Note); err != nil {
		return writeError(err)
	}
	success(ctx, "projeto.status_alterado", projectResource(id), map[string]any{"status": in.Status})
	return nil
}

// ---------------------------------------------------------------------------
// Membros
// ---------------------------------------------------------------------------

// Vinculação
func (s *Service) AddMember(ctx context.Context, id string, in MemberInput) error {
	const action = "projeto.integrante_adicionado"
	rgm := strings.TrimSpace(in.RGM)
	if rgm == "" {
		return apperr.Invalid(msgRGMRequired)
	}
	p, err := s.load(ctx, id)
	if err != nil {
		return err
	}
	if slices.Contains(p.Members, rgm) {
		return apperr.Conflict(msgAlreadyMember(rgm))
	}
	if len(p.Members) >= MaxMembers {
		return apperr.Conflict(msgGroupFull)
	}

	enrolled, err := s.academic.IsEnrolled(ctx, rgm)
	if err != nil {
		return apperr.Internal("Não foi possível validar a matrícula. Tente novamente em instantes.", err)
	}

	if !enrolled {
		hasAccount, err := s.accounts.StudentExists(ctx, rgm)
		if err != nil {
			return apperr.Internal("Não foi possível validar a matrícula. Tente novamente em instantes.", err)
		}
		if !hasAccount {
			failure(ctx, action, msgNotPreauthorized, projectResource(id), map[string]any{"rgm": rgm})
			return apperr.NotFound(msgNotPreauthorized)
		}
	}

	other, taken, err := s.store.ProjectOfMember(ctx, rgm)
	if err != nil {
		return apperr.Internal("Não foi possível validar o integrante. Tente novamente em instantes.", err)
	}
	if taken {
		failure(ctx, action, "Este RGM já é integrante de outro projeto.", projectResource(id), map[string]any{"rgm": rgm, "outroProjetoId": other.ID})
		return apperr.Conflict(msgInNamedProject(rgm, other.Name))
	}

	switch err := s.store.AddMember(ctx, id, rgm, p.Members); {
	case errors.Is(err, errMemberTaken):
		return apperr.Conflict(msgInOtherProject(rgm))
	case errors.Is(err, errStale):
		return apperr.Conflict(msgGroupChanged)
	case err != nil:
		return apperr.Internal("Não foi possível adicionar o integrante. Tente novamente em instantes.", err)
	}
	success(ctx, action, projectResource(id), map[string]any{"rgm": rgm})
	return nil
}

// Desvinculação
func (s *Service) RemoveMember(ctx context.Context, id string, in MemberInput) error {
	rgm := strings.TrimSpace(in.RGM)
	if rgm == "" {
		return apperr.Invalid(msgRGMRequired)
	}
	switch err := s.store.RemoveMember(ctx, id, rgm); {
	case errors.Is(err, errNotFound):
		return apperr.NotFound(msgProjectNotFound)
	case errors.Is(err, errNotMember):
		return apperr.NotFound(msgNotMember(rgm))
	case errors.Is(err, errStale):
		return apperr.Conflict(msgGroupChanged)
	case err != nil:
		return apperr.Internal("Não foi possível remover o integrante. Tente novamente em instantes.", err)
	}
	success(ctx, "projeto.integrante_removido", projectResource(id), map[string]any{"rgm": rgm})
	return nil
}

// ---------------------------------------------------------------------------
// Projeto próprio
// ---------------------------------------------------------------------------

// Criação
func (s *Service) CreateOwnProject(ctx context.Context, student actor.Actor, in ProjectInput) (Project, error) {
	fail := func(reason string) { failure(ctx, "projeto.criado_pelo_aluno", reason, nil, nil) }
	rgm := student.RGM()

	in = in.normalized()
	if msg := in.validate(); msg != "" {
		return Project{}, apperr.Invalid(msg)
	}
	members := group(rgm, in.Members)
	if len(members) > MaxMembers {
		return Project{}, apperr.Invalid(msgGroupTooLarge)
	}

	cohorts, err := s.academic.CohortsOf(ctx, members)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a sua matrícula. Tente novamente em instantes.", err)
	}
	cohort := cohorts[rgm]
	if cohort == "" {
		fail("Este RGM não está vinculado a nenhuma turma.")
		return Project{}, apperr.Forbidden(msgNoCohort)
	}
	programID, hasProgram, err := s.academic.ProgramOfCohort(ctx, cohort)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a turma. Tente novamente em instantes.", err)
	}
	if !hasProgram {
		fail("turma sem programa de PFC")
		return Project{}, apperr.Conflict(msgCohortWithoutProgram)
	}
	taken, err := s.store.ProjectsOfMembers(ctx, members)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar os integrantes. Tente novamente em instantes.", err)
	}
	for _, r := range members {
		if same, err := s.sameClass(ctx, cohorts[r], cohort); err != nil {
			return Project{}, apperr.Internal("Não foi possível validar os integrantes. Tente novamente em instantes.", err)
		} else if !same {
			fail("integrante fora da turma")
			return Project{}, apperr.Invalid(msgNotInCohort(r))
		}
		if _, ok := taken[r]; ok {
			fail("integrante já está em um projeto")
			if r == rgm {
				return Project{}, apperr.Conflict(msgAlreadyInProject)
			}
			return Project{}, apperr.Conflict(msgInOtherProject(r))
		}
	}

	p := Project{ID: s.newID(), Name: in.Name, Description: in.Description, ProgramID: programID, Members: []string{rgm}}
	err = s.store.CreateProject(ctx, p)
	if errors.Is(err, errMemberTaken) {
		fail("integrante já está em um projeto")
		return Project{}, apperr.Conflict(msgAlreadyInProject)
	}
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível criar o projeto. Tente novamente em instantes.", err)
	}

	invited := []string{}
	for _, classmate := range members[1:] {
		inv, err := s.invite(ctx, p, classmate, student.Name)
		if err != nil {
			slog.WarnContext(ctx, "invitation not created", "project", p.ID, "rgm", classmate, "error", err)
			continue
		}
		s.notify(ctx, inv)
		invited = append(invited, classmate)
	}

	success(ctx, "projeto.criado_pelo_aluno", projectResource(p.ID), map[string]any{"programaId": programID, "nome": p.Name, "convidados": invited})
	return p, nil
}

// ---------------------------------------------------------------------------
// Convites
// ---------------------------------------------------------------------------

// Convite
func (s *Service) invite(ctx context.Context, p Project, rgm, invitedBy string) (Invitation, error) {
	inv := Invitation{
		ProjectID:   p.ID,
		ProjectName: p.Name,
		RGM:         rgm,
		InvitedBy:   invitedBy,
		CreatedAt:   s.now().UTC().Format(time.RFC3339),
	}
	return inv, s.store.CreateInvitation(ctx, inv)
}

// Listagem
func (s *Service) InvitationsOf(ctx context.Context, rgm string) ([]Invitation, error) {
	invitations, err := s.store.InvitationsOfStudent(ctx, rgm)
	if err != nil {
		return nil, apperr.Internal("Não foi possível carregar os convites. Tente novamente em instantes.", err)
	}
	return invitations, nil
}

// Aceite
func (s *Service) AcceptInvitation(ctx context.Context, rgm, projectID string) (Project, error) {
	fail := func(reason string) { failure(ctx, "convite.aceito", reason, projectResource(projectID), nil) }

	exists, err := s.store.InvitationExists(ctx, projectID, rgm)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível carregar o convite. Tente novamente em instantes.", err)
	}
	if !exists {
		return Project{}, apperr.NotFound(msgInvitationNotFound)
	}
	p, found, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível carregar o grupo. Tente novamente em instantes.", err)
	}
	if !found {
		if err := s.store.DeleteInvitation(ctx, projectID, rgm); err != nil {
			slog.WarnContext(ctx, "orphan invitation not deleted", "project", projectID, "rgm", rgm, "error", err)
		}
		fail("grupo não existe mais")
		return Project{}, apperr.NotFound(msgGroupGone)
	}

	_, taken, err := s.store.ProjectOfMember(ctx, rgm)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a sua participação. Tente novamente em instantes.", err)
	}
	if taken {
		fail("aluno já está em um projeto")
		return Project{}, apperr.Conflict(msgAlreadyInProject)
	}
	cohort, err := s.academic.CohortOf(ctx, rgm)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a sua matrícula. Tente novamente em instantes.", err)
	}
	programID, hasProgram, err := s.academic.ProgramOfCohort(ctx, cohort)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a sua turma. Tente novamente em instantes.", err)
	}
	eligible, err := s.eligible(ctx, cohort, hasProgram, programID, p.ProgramID)
	if err != nil {
		return Project{}, apperr.Internal("Não foi possível validar a sua turma. Tente novamente em instantes.", err)
	}
	if !eligible {
		fail("aluno fora da turma do grupo")
		return Project{}, apperr.Conflict(msgOutsideGroupCohort)
	}

	switch err := s.store.AddMember(ctx, projectID, rgm, p.Members); {
	case errors.Is(err, errMemberTaken):
		fail("aluno já está em um projeto")
		return Project{}, apperr.Conflict(msgAlreadyInProject)
	case errors.Is(err, errStale):
		fail("grupo cheio ou aluno já é integrante")
		return Project{}, apperr.Conflict(msgCannotJoin)
	case err != nil:
		return Project{}, apperr.Internal("Não foi possível entrar no grupo. Tente novamente em instantes.", err)
	}

	pending, err := s.store.InvitationsOfStudent(ctx, rgm)
	if err != nil {
		slog.WarnContext(ctx, "invitations not cleaned up", "rgm", rgm, "error", err)
	}
	for _, inv := range pending {
		if err := s.store.DeleteInvitation(ctx, inv.ProjectID, rgm); err != nil && !errors.Is(err, errNotFound) {
			slog.WarnContext(ctx, "invitation not cleaned up", "project", inv.ProjectID, "rgm", rgm, "error", err)
		}
	}

	success(ctx, "convite.aceito", projectResource(projectID), map[string]any{"rgm": rgm})
	p.Members = append(p.Members, rgm)
	return p, nil
}

// Recusa
func (s *Service) DeclineInvitation(ctx context.Context, rgm, projectID string) error {
	switch err := s.store.DeleteInvitation(ctx, projectID, rgm); {
	case errors.Is(err, errNotFound):
		return apperr.NotFound(msgInvitationNotFound)
	case err != nil:
		return apperr.Internal("Não foi possível recusar o convite. Tente novamente em instantes.", err)
	}
	success(ctx, "convite.recusado", projectResource(projectID), map[string]any{"rgm": rgm})
	return nil
}

// Listagem
func (s *Service) InvitationsOfProject(ctx context.Context, viewer actor.Actor, projectID string) ([]Invitation, error) {
	p, err := s.load(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if !CanView(viewer, p) {
		return nil, apperr.Forbidden(msgMembersAndStaffOnly)
	}
	invitations, err := s.store.InvitationsOfProject(ctx, p.ID)
	if err != nil {
		return nil, apperr.Internal("Não foi possível carregar os convites. Tente novamente em instantes.", err)
	}
	if len(invitations) == 0 {
		return invitations, nil
	}
	rgms := make([]string, len(invitations))
	for i, inv := range invitations {
		rgms[i] = inv.RGM
	}
	names, err := s.accounts.StudentNames(ctx, rgms)
	if err != nil {
		slog.WarnContext(ctx, "guest names not loaded", "project", p.ID, "error", err)
	}
	for i := range invitations {
		invitations[i].Name = names[invitations[i].RGM]
	}
	return invitations, nil
}

// Convite
func (s *Service) Invite(ctx context.Context, member actor.Actor, projectID string, in MemberInput) (Invitation, error) {
	p, err := s.load(ctx, projectID)
	if err != nil {
		return Invitation{}, err
	}
	fail := func(reason string) { failure(ctx, "convite.enviado", reason, projectResource(p.ID), nil) }
	if !IsMember(member, p) {
		fail("apenas integrantes podem convidar")
		return Invitation{}, apperr.Forbidden(msgMembersOnlyInvite)
	}
	classmate := strings.TrimSpace(in.RGM)
	if classmate == "" {
		return Invitation{}, apperr.Invalid(msgRGMRequired)
	}
	if slices.Contains(p.Members, classmate) {
		return Invitation{}, apperr.Conflict(msgAlreadyMember(classmate))
	}

	cohort, err := s.academic.CohortOf(ctx, classmate)
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível validar o convidado. Tente novamente em instantes.", err)
	}
	programID, hasProgram, err := s.academic.ProgramOfCohort(ctx, cohort)
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível validar o convidado. Tente novamente em instantes.", err)
	}
	eligible, err := s.eligible(ctx, cohort, hasProgram, programID, p.ProgramID)
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível validar o convidado. Tente novamente em instantes.", err)
	}
	if !eligible {
		fail("convidado fora da turma do grupo")
		return Invitation{}, apperr.Invalid(msgNotInGroupCohort(classmate))
	}
	_, taken, err := s.store.ProjectOfMember(ctx, classmate)
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível validar o convidado. Tente novamente em instantes.", err)
	}
	if taken {
		fail("convidado já está em um projeto")
		return Invitation{}, apperr.Conflict(msgInOtherProject(classmate))
	}
	pending, err := s.store.InvitationsOfProject(ctx, p.ID)
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível validar o tamanho do grupo. Tente novamente em instantes.", err)
	}
	if len(p.Members)+len(pending) >= MaxMembers {
		fail("grupo cheio")
		return Invitation{}, apperr.Conflict(msgGroupFullWithPending)
	}

	inv, err := s.invite(ctx, p, classmate, member.Name)
	if errors.Is(err, errDuplicate) {
		return Invitation{}, apperr.Conflict(msgAlreadyInvited(classmate))
	}
	if err != nil {
		return Invitation{}, apperr.Internal("Não foi possível enviar o convite. Tente novamente em instantes.", err)
	}
	s.notify(ctx, inv)
	success(ctx, "convite.enviado", projectResource(p.ID), map[string]any{"rgm": classmate})
	return inv, nil
}

// Cancelamento
func (s *Service) CancelInvitation(ctx context.Context, member actor.Actor, projectID, rgm string) error {
	p, err := s.load(ctx, projectID)
	if err != nil {
		return err
	}
	if !IsMember(member, p) {
		failure(ctx, "convite.cancelado", "apenas integrantes podem cancelar", projectResource(p.ID), nil)
		return apperr.Forbidden(msgMembersOnlyCancel)
	}
	switch err := s.store.DeleteInvitation(ctx, p.ID, rgm); {
	case errors.Is(err, errNotFound):
		return apperr.NotFound(msgInvitationNotFound)
	case err != nil:
		return apperr.Internal("Não foi possível cancelar o convite. Tente novamente em instantes.", err)
	}
	success(ctx, "convite.cancelado", projectResource(p.ID), map[string]any{"rgm": rgm})
	return nil
}
