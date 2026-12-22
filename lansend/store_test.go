package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreAddGetDel(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	it := st.Add("aaaa1111", "a.txt", 2, "text", "hi", "u1", "dev", "")
	if err := os.WriteFile(filepath.Join(dir, it.ID), []byte("hi"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, ok := st.Get(it.ID); !ok || got.ID != it.ID {
		t.Fatalf("按 ID 查不到")
	}
	if got, ok := st.Get(it.Code); !ok || got.ID != it.ID {
		t.Fatalf("按编号查不到")
	}
	st2, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st2.List()) != 1 {
		t.Fatalf("重新打开后条目数 = %d，想要 1", len(st2.List()))
	}
	if !st.Del(it.Code) {
		t.Fatalf("按编号删除失败")
	}
	if _, err := os.Stat(filepath.Join(dir, it.ID)); !os.IsNotExist(err) {
		t.Fatalf("正文文件没删掉")
	}
	if _, ok := st.Get(it.ID); ok {
		t.Fatalf("删掉后还能查到")
	}
}

func TestGetPrefersExactID(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	// 故意让 B 的编号等于 A 的 ID，且 B 排在前面
	st.items = []Item{
		{ID: "bbbb", Code: "111111"},
		{ID: "111111", Code: "222222"},
	}
	got, ok := st.Get("111111")
	if !ok || got.ID != "111111" {
		t.Fatalf("Get 应按完整 ID 优先，拿到 %q", got.ID)
	}
}

func TestNextCodeSkipsTaken(t *testing.T) {
	s := &Store{}
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		code := fmt.Sprintf("%06d", i)
		seen[code] = true
		s.items = append(s.items, Item{ID: fmt.Sprintf("old%d", i), Code: code})
	}
	for i := 0; i < 50; i++ {
		code := s.nextCodeLocked()
		if seen[code] {
			t.Fatalf("nextCodeLocked 返回了已占用的编号 %s", code)
		}
		seen[code] = true
		s.items = append(s.items, Item{ID: fmt.Sprintf("new%d", i), Code: code})
	}
}

func TestAddDedupesByCID(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	first := st.Add("first001", "a.txt", 2, "text", "hi", "u1", "dev", "cid123")
	again := st.Add("second01", "b.txt", 2, "text", "hi", "u1", "dev", "cid123")
	if again.ID != first.ID {
		t.Fatalf("重复 cid 返回了 %q，想要 %q", again.ID, first.ID)
	}
	if len(st.List()) != 1 {
		t.Fatalf("重复 cid 后条目数 = %d，想要 1", len(st.List()))
	}
	if got, ok := st.GetByCID("cid123"); !ok || got.ID != first.ID {
		t.Fatalf("GetByCID 没找到已有消息")
	}
	other := st.Add("third001", "c.txt", 2, "text", "yo", "u1", "dev", "")
	if other.ID == first.ID || len(st.List()) != 2 {
		t.Fatalf("空 cid 不应被去重")
	}
}

func TestStoreCleanup(t *testing.T) {
	dir := t.TempDir()
	st, _ := NewStore(dir)
	old := st.Add("old00001", "old.txt", 1, "file", "", "", "", "")
	fresh := st.Add("new00001", "new.txt", 1, "file", "", "", "", "")
	st.mu.Lock()
	st.items[0].Time = time.Now().Add(-8 * 24 * time.Hour).Unix()
	st.mu.Unlock()
	for _, id := range []string{old.ID, fresh.ID} {
		if err := os.WriteFile(filepath.Join(dir, id), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if n := st.Cleanup(7 * 24 * time.Hour); n != 1 {
		t.Fatalf("清理数量 = %d，想要 1", n)
	}
	left := st.List()
	if len(left) != 1 || left[0].ID != fresh.ID {
		t.Fatalf("留下的条目不对: %+v", left)
	}
	if _, err := os.Stat(filepath.Join(dir, old.ID)); !os.IsNotExist(err) {
		t.Fatalf("过期文件没删掉")
	}
}

func TestCorruptMeta(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte("{broken"), 0644); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.List()) != 0 {
		t.Fatalf("损坏的 meta 不该读出条目")
	}
	if _, err := os.Stat(filepath.Join(dir, "meta.json.bad")); err != nil {
		t.Fatalf("坏文件没有改名保留: %v", err)
	}
}
