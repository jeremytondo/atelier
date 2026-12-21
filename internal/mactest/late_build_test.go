package mactest

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func TestLateBuildAfterCancel(t *testing.T) {
	f, q := approvalFixture(t)
	waiting := q
	waiting.Artifact = nil
	first := f.prepareForTest(t, waiting, "needs_build")
	if _, err := testclient.Call(t, f.c, "mac_test.cancel_preparation", encode(requestRef{f.id, first.ID})); err != nil {
		t.Fatal(err)
	}
	refuse := func(call prepareCall, reason string) {
		t.Helper()
		if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(call)); e == nil || e.Data.Code != rpc.CodeRefused || !strings.Contains(e.Message, reason) || !strings.Contains(e.Message, "mac_test.inventory") || strings.Contains(e.Message, first.ID) {
			t.Fatal("expected refusal", e)
		}
	}
	late := prepareCall{q, &first.ID}
	refuse(late, "no longer pending")
	if len(f.inventory(t).Pending) != 0 {
		t.Fatal("late artifact created another request after cancellation")
	}
	next := f.prepareForTest(t, waiting, "needs_build")
	refuse(late, "different request")
	refuse(prepareCall{prepareParams: q}, "requires expected_request_id")
	refuse(prepareCall{q, new("")}, "original expected_request_id")
	wrong := q
	wrong.Permissions = []string{"microphone"}
	refuse(prepareCall{wrong, &next.ID}, "ordered checks differ")
	path := filepath.Join(f.root, requestDir, next.ID+".zip")
	if got := f.inventory(t).Pending; len(got) != 1 || got[0].ID != next.ID || got[0].Artifact != nil || !absent(path) {
		t.Fatal("changed replacement")
	}
	f.prepareForTest(t, q, "needs_owner", next.ID)
	replacement := q
	replacement.Artifact = new(demo("other"))
	refuse(prepareCall{replacement, &next.ID}, "artifact differs")
	if os.Remove(path) != nil {
		t.Fatal("missing pinned build")
	}
	write(t, path, "truncated")
	if _, e := testclient.Call(t, f.c, "mac_test.prepare", encode(prepareCall{q, &next.ID})); e == nil {
		t.Fatal("overwrote damaged ZIP")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "truncated" {
		t.Fatal("lost unexpected content")
	}
	if err := os.Rename(path, path+".isolated"); err != nil {
		t.Fatal(err)
	}
	f.prepareForTest(t, q, "needs_owner", next.ID)
	if data, err := os.ReadFile(path); err != nil || string(data) != "signed" {
		t.Fatal("restore failed")
	}
}

func TestPublishZIP(t *testing.T) {
	dir, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	const name = "request.zip"
	broken := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if publishZIP(dir, name, broken) {
		t.Fatal("published partial input")
	}
	if files, err := os.ReadDir(dir.Name()); err != nil || len(files) != 0 {
		t.Fatal("left partial ZIP")
	}
	if !publishZIP(dir, name, strings.NewReader("complete")) || publishZIP(dir, name, strings.NewReader("replacement")) {
		t.Fatal("expected exclusive publication")
	}
	if data, err := dir.ReadFile(name); err != nil || string(data) != "complete" {
		t.Fatal("overwrote existing ZIP")
	}
	if files, err := os.ReadDir(dir.Name()); err != nil || len(files) != 1 || files[0].Name() != name {
		t.Fatal("left temporary ZIP")
	}
}
