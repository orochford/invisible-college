package webtools

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"dixie/internal/agent"
)

// The kanban board: list_tasks, get_task, create_task, update_task (tools.py "board").

var taskStatuses = []string{"backlog", "in_progress", "review", "done"}

func init() {
	add("list_tasks", listTasks, hasDB)
	add("get_task", getTask, hasDB)
	add("create_task", createTask, hasDB)
	add("update_task", updateTask, hasDB)
}

type task struct {
	ID                         int
	Title, Description, Status string
	AgentID                    *int64
	AgentName                  *string
	Result                     string
	Position                   int
}

const taskSelect = "SELECT t.id, t.title, t.description, t.status, t.agent_id, a.name, t.result, t.position " +
	"FROM tasks t LEFT JOIN agents a ON a.id=t.agent_id"

func scanTask(row pgx.Row) (*task, error) {
	var t task
	err := row.Scan(&t.ID, &t.Title, &t.Description, &t.Status, &t.AgentID, &t.AgentName, &t.Result, &t.Position)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (t *task) agentName() string {
	if t.AgentName == nil || *t.AgentName == "" {
		return "-"
	}
	return *t.AgentName
}

func loadTask(ctx context.Context, env *agent.NativeEnv, id int) (*task, error) {
	return scanTask(env.DB.QueryRow(ctx, taskSelect+" WHERE t.id=$1", id))
}

// checkStatus is TaskStatus(value).
func checkStatus(v any) (string, error) {
	s, ok := v.(string)
	if ok {
		for _, x := range taskStatuses {
			if x == s {
				return s, nil
			}
		}
	}
	return "", &ValueError{agent.PyRepr(v) + " is not a valid TaskStatus"}
}

func listTasks(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	rows, err := env.DB.Query(ctx, taskSelect+" ORDER BY t.status, t.position, t.id")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	status := a.Str("status", "")
	var lines []string
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return "", err
		}
		if status != "" && t.Status != status {
			continue
		}
		line := fmt.Sprintf("#%d [%s] %s (agent: %s)", t.ID, t.Status, t.Title, t.agentName())
		if t.Result != "" {
			line += " [has result]"
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "No tasks.", nil
	}
	return strings.Join(lines, "\n"), nil
}

func getTask(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	id, err := intArg(a, "task_id", 0)
	if err != nil {
		return "", err
	}
	t, err := loadTask(ctx, env, id)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", agent.Errorf("no task #%d", id)
	}
	return truncate(fmt.Sprintf("#%d [%s] %s\nagent: %s\n\nDescription:\n%s\n\nResult:\n%s", t.ID, t.Status, t.Title,
		t.agentName(), or(t.Description, "(none)"), or(t.Result, "(none)"))), nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func agentByName(ctx context.Context, env *agent.NativeEnv, name string) (*agent.Agent, error) {
	var id int64
	err := env.DB.QueryRow(ctx, "SELECT id FROM agents WHERE lower(name)=lower($1) ORDER BY id LIMIT 1", name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ag, err := agent.GetAgent(ctx, env.DB, id)
	if err != nil {
		return nil, err
	}
	return &ag, nil
}

func createTask(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	title, desc := a.Str("title", ""), a.Str("description", "")
	var agentID *int64
	if name := a.Str("agent", ""); name != "" {
		ag, err := agentByName(ctx, env, name)
		if err != nil {
			return "", err
		}
		if ag == nil {
			return "", agent.Errorf("no agent named '%s'", name)
		}
		agentID = &ag.ID
	}
	var sv any = "backlog"
	if v, ok := a["status"]; ok {
		sv = v
	}
	status, err := checkStatus(sv)
	if err != nil {
		return "", err
	}
	var id int
	err = env.DB.QueryRow(ctx, "INSERT INTO tasks(title,description,agent_id,status,position) VALUES($1,$2,$3,$4,"+
		"(SELECT coalesce(max(position),0)+1 FROM tasks WHERE status=$4)) RETURNING id", title, desc, agentID, status).Scan(&id)
	if err != nil {
		return "", err
	}
	t, err := loadTask(ctx, env, id)
	if err != nil || t == nil {
		return "", err
	}
	out := fmt.Sprintf("Created task #%d '%s' in %s", t.ID, t.Title, t.Status)
	if t.AgentName != nil && *t.AgentName != "" {
		out += " for " + *t.AgentName
	}
	return out, nil
}

func updateTask(ctx context.Context, env *agent.NativeEnv, call agent.Call, a agent.Args) (string, error) {
	id, err := intArg(a, "task_id", 0)
	if err != nil {
		return "", err
	}
	t, err := loadTask(ctx, env, id)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", agent.Errorf("no task #%d", id)
	}
	if a.Bool("status", false) {
		if t.Status, err = checkStatus(a["status"]); err != nil {
			return "", err
		}
	}
	if a.Bool("title", false) {
		t.Title = a.Str("title", "")
	}
	if a.Bool("append_result", false) {
		if t.Result != "" {
			t.Result += "\n\n"
		}
		t.Result += a.Str("append_result", "")
	}
	_, err = env.DB.Exec(ctx, "UPDATE tasks SET title=$2, description=$3, status=$4, agent_id=$5, result=$6, "+
		"position=$7, updated_at=now() WHERE id=$1", t.ID, t.Title, t.Description, t.Status, t.AgentID, t.Result, t.Position)
	if err != nil {
		return "", err
	}
	if t, err = loadTask(ctx, env, id); err != nil || t == nil {
		return "", err
	}
	return fmt.Sprintf("Task #%d is now '%s' in %s.", t.ID, t.Title, t.Status), nil
}
