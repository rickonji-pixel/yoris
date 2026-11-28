package webapp

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskdb"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

type taskScope struct {
	ProjectID string `json:"project_id"`
	SessionID string `json:"session_id"`
}

func queryScope(r *http.Request) taskScope {
	return taskScope{r.URL.Query().Get("project_id"), r.URL.Query().Get("session_id")}
}

func (scope taskScope) matches(project, session string) bool {
	return (scope.ProjectID == "" || scope.ProjectID == project) &&
		(scope.SessionID == "" || scope.SessionID == session)
}

func (scope taskScope) valid() bool {
	return (scope.ProjectID == "" || taskstate.ValidID.MatchString(scope.ProjectID)) &&
		(scope.SessionID == "" || taskstate.ValidID.MatchString(scope.SessionID))
}

// resolve checks the complete relationship, including when only a session ID was supplied.
func (scope taskScope) resolve(db *taskdb.DB) (taskScope, error) {
	if scope.SessionID != "" {
		session, err := db.GetSession(scope.SessionID)
		if err != nil {
			return scope, err
		}
		if !scope.matches(session.ProjectID, session.ID) {
			return scope, sql.ErrNoRows
		}
		scope.ProjectID = session.ProjectID
	} else if scope.ProjectID != "" {
		if _, err := db.GetProject(scope.ProjectID); err != nil {
			return scope, err
		}
	}
	return scope, nil
}

func hierarchyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		apiError(w, 404, "当前范围内没有找到对应的项目、会话或任务")
	case errors.Is(err, taskdb.ErrSessionBusy):
		apiError(w, 409, "当前会话还有未结束的任务，请先完成、恢复或停止它")
	case errors.Is(err, taskdb.ErrConflict):
		apiError(w, 409, "请求与已保存的任务记录冲突")
	default:
		apiError(w, 500, err.Error())
	}
}

func hierarchyMethod(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodPost {
		return true
	}
	w.Header().Set("Allow", "GET, POST")
	apiError(w, 405, "GET or POST required")
	return false
}

func validTitle(w http.ResponseWriter, title string) bool {
	if title != "" && utf8.RuneCountInString(title) <= 100 {
		return true
	}
	apiError(w, 400, "名称长度应为 1 到 100 个字")
	return false
}

func (s *Server) projects(w http.ResponseWriter, r *http.Request) {
	if !hierarchyMethod(w, r) {
		return
	}
	if r.Method == http.MethodGet {
		rows, err := s.db.ListProjects()
		if err != nil {
			hierarchyError(w, err)
			return
		}
		reply(w, 200, rows)
		return
	}
	var input struct {
		Title string `json:"title"`
	}
	if !body(w, r, &input) {
		return
	}
	title := strings.TrimSpace(input.Title)
	if !validTitle(w, title) {
		return
	}
	id := randomID()
	if err := s.db.CreateProject(id, title); err != nil {
		hierarchyError(w, err)
		return
	}
	reply(w, 201, map[string]string{"id": id, "title": title})
}

func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	if !hierarchyMethod(w, r) {
		return
	}
	project := r.URL.Query().Get("project_id")
	var input struct {
		ProjectID string `json:"project_id"`
		Title     string `json:"title"`
	}
	if r.Method == http.MethodPost {
		if !body(w, r, &input) {
			return
		}
		if project != "" && input.ProjectID != "" && project != input.ProjectID {
			apiError(w, 400, "项目编号不一致")
			return
		}
		if input.ProjectID != "" {
			project = input.ProjectID
		}
	}
	if project == "" {
		project = taskdb.DefaultProjectID
	}
	if r.Method == http.MethodGet {
		rows, err := s.db.ListSessions(project)
		if err != nil {
			hierarchyError(w, err)
			return
		}
		reply(w, 200, rows)
		return
	}
	title := strings.TrimSpace(input.Title)
	if !validTitle(w, title) {
		return
	}
	id := randomID()
	if err := s.db.CreateSession(project, id, title); err != nil {
		hierarchyError(w, err)
		return
	}
	reply(w, 201, map[string]string{"id": id, "title": title, "project_id": project})
}
