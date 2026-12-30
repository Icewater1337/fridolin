package cloud

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestUnder(t *testing.T) {
	ctx := context.Background()
	all, err := NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := Under(all, "kept/a"), Under(all, "kept/ab")
	for st, key := range map[ObjectStore]string{a: "x/one.pdf", b: "two.pdf", all: "three.pdf"} {
		if err := st.Put(ctx, key, strings.NewReader(key)); err != nil {
			t.Fatal(err)
		}
	}
	list, err := a.List(ctx, "")
	if err != nil || len(list) != 1 || list[0].Key != "x/one.pdf" {
		t.Fatalf("a lists %+v, %v", list, err)
	}
	if list, err = a.List(ctx, "x"); err != nil || len(list) != 1 || list[0].Key != "x/one.pdf" {
		t.Errorf("a lists %+v below x, %v", list, err)
	}
	rc, err := a.Get(ctx, "x/one.pdf")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if info, err := all.Stat(ctx, "kept/a/x/one.pdf"); err != nil || string(data) != "x/one.pdf" || info.Size != int64(len(data)) {
		t.Errorf("%q, %+v, %v", data, info, err)
	}
	if info, err := a.Stat(ctx, "x/one.pdf"); err != nil || info.Key != "x/one.pdf" {
		t.Errorf("%+v, %v", info, err)
	}
	if _, err := a.Stat(ctx, "two.pdf"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a finds b's: %v", err)
	}
	for _, key := range []string{"", "../ab/two.pdf", "/x"} {
		if err := a.Delete(ctx, key); err == nil {
			t.Errorf("deleted %q", key)
		}
	}
	if err := a.Delete(ctx, "x/one.pdf"); err != nil {
		t.Fatal(err)
	}
	if list, err := all.List(ctx, ""); err != nil || len(list) != 2 {
		t.Errorf("left: %+v, %v", list, err)
	}
}
