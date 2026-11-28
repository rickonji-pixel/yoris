package taskdb

import (
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"testing"
)

func TestControlAndOwnershipSurviveReopen(t *testing.T) {
	home := t.TempDir()
	d, e := Open(home)
	if e != nil {
		t.Fatal(e)
	}
	s := taskstate.State{ID: "t1", SessionID: "s1", Goal: "example", Status: "running", Revision: 1}
	if e = d.Claim(s, "owner1"); e != nil {
		t.Fatal(e)
	}
	if e = d.Project(s, "owner1"); e != nil {
		t.Fatal(e)
	}
	c := Control{ID: "approval1", TaskID: "t1", Step: 3, Kind: "approval", Binding: "frozen", Payload: []byte(`{}`)}
	if e = d.Request(c); e != nil {
		t.Fatal(e)
	}
	if e = d.Decide(c.ID, c.TaskID, "reject"); e != nil {
		t.Fatal(e)
	}
	if e = d.Decide(c.ID, c.TaskID, "approve"); e == nil {
		t.Fatal("duplicate decision accepted")
	}
	if e = d.Cancel("t1"); e != nil {
		t.Fatal(e)
	}
	d.Close()
	d, e = Open(home)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	saved, e := d.Control(c.ID)
	if e != nil || saved.Decision != "reject" || saved.Step != 3 {
		t.Fatal(saved, e)
	}
	if yes, e := d.Cancelled("t1"); e != nil || !yes {
		t.Fatal("lost cancel", e)
	}
	if e = d.Project(s, "wrong-owner"); e == nil {
		t.Fatal("accepted old owner")
	}
	rows, e := d.Tasks()
	if e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
}
