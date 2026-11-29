package webtools

import "testing"

func TestBoardParity(t *testing.T) {
	d := newDB(t)
	d.exec(t, "INSERT INTO agents(name, system_prompt) VALUES('Scribe', 'x')")
	calls := []tcall{
		{Name: "list_tasks", Args: `{}`},
		{Name: "create_task", Args: `{"title":"Read the Condon report","description":"all of it","agent":"scribe"}`},
		{Name: "create_task", Args: `{"title":"Second","status":"review"}`},
		{Name: "create_task", Args: `{"title":"Bad","status":"nope"}`},
		{Name: "create_task", Args: `{"title":"Ghost","agent":"nobody"}`},
		{Name: "create_task", Args: `{"description":"no title"}`},
		{Name: "create_task", Args: `{"title":"x","colour":"red"}`},
		{Name: "list_tasks", Args: `{}`},
		{Name: "list_tasks", Args: `{"status":"review"}`},
		{Name: "list_tasks", Args: `{"status":"done"}`},
		{Name: "update_task", Args: `{"task_id":1,"status":"done","append_result":"Found 3 cases."}`},
		{Name: "update_task", Args: `{"task_id":1,"append_result":"And a 4th.","title":""}`},
		{Name: "update_task", Args: `{"task_id":99}`},
		{Name: "update_task", Args: `{"task_id":2,"status":"limbo"}`},
		{Name: "get_task", Args: `{"task_id":1}`},
		{Name: "get_task", Args: `{"task_id":2}`},
		{Name: "get_task", Args: `{"task_id":42}`},
		{Name: "list_tasks", Args: `{}`},
	}
	py := pyRun(t, d, calls, nil)
	d.exec(t, "TRUNCATE tasks RESTART IDENTITY")
	gol := goRun(t, d.env(), d.AgentID, calls)
	same(t, calls, py, gol)
}
