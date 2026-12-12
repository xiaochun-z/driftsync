package selective

import (
	"os"
	"testing"
)

func TestShouldSyncBasic(t *testing.T) {
	l, err := Load("")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !l.ShouldSync("a/b.txt", false) {
		t.Fatalf("default should sync")
	}
}

func TestIncludeExclude(t *testing.T) {
	tmp := t.TempDir()
	path := tmp + "/sync_list"
	content := "/docs\n-*.tmp\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}

	if !l.ShouldSync("docs/readme.md", false) {
		t.Fatal("should include /docs")
	}
	if l.ShouldSync("misc/a.tmp", false) {
		t.Fatal("should exclude *.tmp")
	}
}

func TestTextList_IncludeDocs_ExcludeWorkJson(t *testing.T) {
	// 文本清单规则：
	//  1) 包含 /docs 整个子树
	//  2) 排除 /docs/work.json 单个文件（排除优先级高于包含）
	tmp := t.TempDir()
	path := tmp + "/sync_list"
	content := "/docs\n-/docs/work.json\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	// 命中包含
	if !l.ShouldSync("docs/readme.md", false) {
		t.Fatalf("docs/readme.md should be included")
	}
	if !l.ShouldSync("docs/sub/note.txt", false) {
		t.Fatalf("docs/sub/note.txt should be included")
	}

	// 被精确排除
	if l.ShouldSync("docs/work.json", false) {
		t.Fatalf("docs/work.json should be excluded")
	}

	// 相邻但不同名的文件不受排除影响
	if !l.ShouldSync("docs/work2.json", false) {
		t.Fatalf("docs/work2.json should be included")
	}

	// 子目录下的 work.json 也不该被这条单文件排除命中
	if !l.ShouldSync("docs/sub/work.json", false) {
		t.Fatalf("docs/sub/work.json should be included (exclude only targets /docs/work.json)")
	}
}

func TestYAML_IncludeDocs_ExcludeWorkJson(t *testing.T) {
	// include: ["/docs"], exclude: ["/docs/work.json"]
	l := FromYAML([]string{"/docs"}, []string{"/docs/work.json"})

	if !l.HasRules {
		t.Fatalf("yaml rules should be loaded")
	}

	if !l.ShouldSync("docs/readme.md", false) {
		t.Fatalf("docs/readme.md should be included")
	}
	if !l.ShouldSync("docs/sub/note.txt", false) {
		t.Fatalf("docs/sub/note.txt should be included")
	}
	if l.ShouldSync("docs/work.json", false) {
		t.Fatalf("docs/work.json should be excluded")
	}
	if !l.ShouldSync("docs/work2.json", false) {
		t.Fatalf("docs/work2.json should be included")
	}
	if !l.ShouldSync("docs/sub/work.json", false) {
		t.Fatalf("docs/sub/work.json should be included (exclude only targets /docs/work.json)")
	}
}

//  1. YAML: include "obsidian", exclude "obsidian/.obsidian/"
//     期望：工作区配置文件被排除；普通笔记允许同步。
func TestFromYAML_ExcludeNestedHiddenDir(t *testing.T) {
	l := FromYAML(
		[]string{"obsidian"},            // include
		[]string{"obsidian/.obsidian/"}, // exclude (directory rule)
	)

	// 被排除的隐藏配置目录下的文件
	if l.ShouldSync("obsidian/.obsidian/workspace.json", false) {
		t.Fatalf("should exclude obsidian/.obsidian/*")
	}
	// 允许的普通内容
	if !l.ShouldSync("obsidian/Note.md", false) {
		t.Fatalf("should include obsidian/Note.md")
	}
}

//  2. 纯文本 sync_list：验证与 YAML 一致的语义。
//     文件内容模拟：
//     obsidian
//     -obsidian/.obsidian/
func TestTextList_ExcludeNestedHiddenDir(t *testing.T) {
	tmp := t.TempDir()
	path := tmp + "/sync_list"

	content := "obsidian\n" + // include anywhere
		"-obsidian/.obsidian/\n" // exclude anywhere (directory)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if l.ShouldSync("obsidian/.obsidian/workspace.json", false) {
		t.Fatalf("should exclude obsidian/.obsidian/* from text list")
	}
	if !l.ShouldSync("obsidian/Note.md", false) {
		t.Fatalf("should include obsidian/Note.md from text list")
	}
}

func TestExcludeSubdirDoesNotExcludeParentDir(t *testing.T) {
	// Exclude deep nested directory
	l := FromYAML(nil, []string{"/Photos/2024"})

	// Ancestor directories must NOT be excluded
	if !l.ShouldSync("Photos", true) {
		t.Fatalf("parent directory /Photos should NOT be excluded when only /Photos/2024 is excluded")
	}

	// Sibling directories / files under parent must NOT be excluded
	if !l.ShouldSync("Photos/2023", true) {
		t.Fatalf("sibling directory /Photos/2023 should NOT be excluded")
	}
	if !l.ShouldSync("Photos/cover.jpg", false) {
		t.Fatalf("file /Photos/cover.jpg should NOT be excluded")
	}

	// Target directory and its contents MUST be excluded
	if l.ShouldSync("Photos/2024", true) {
		t.Fatalf("directory /Photos/2024 should be excluded")
	}
	if l.ShouldSync("Photos/2024/vacation.jpg", false) {
		t.Fatalf("file /Photos/2024/vacation.jpg should be excluded")
	}
}

func TestAnchoredGlobRules(t *testing.T) {
	l := FromYAML(nil, []string{"/*.tmp", "/logs/*.log", "/cache-*"})

	if l.ShouldSync("root.tmp", false) {
		t.Fatal("/*.tmp should exclude root.tmp")
	}
	if !l.ShouldSync("sub/nested.tmp", false) {
		t.Fatal("/*.tmp should NOT exclude sub/nested.tmp")
	}
	if l.ShouldSync("logs/app.log", false) {
		t.Fatal("/logs/*.log should exclude logs/app.log")
	}
	if !l.ShouldSync("logs/readme.txt", false) {
		t.Fatal("/logs/*.log should NOT exclude logs/readme.txt")
	}
	if l.ShouldSync("cache-1/item.bin", false) {
		t.Fatal("/cache-* should exclude descendants of /cache-1")
	}

	inc := FromYAML([]string{"/reports/*.pdf"}, nil)
	if !inc.ShouldSync("reports", true) {
		t.Fatal("/reports/*.pdf must allow traversing parent dir /reports")
	}
	if !inc.ShouldSync("reports/q1.pdf", false) {
		t.Fatal("/reports/*.pdf should include reports/q1.pdf")
	}
	if inc.ShouldSync("reports/q1.txt", false) {
		t.Fatal("/reports/*.pdf should NOT include reports/q1.txt")
	}
}

