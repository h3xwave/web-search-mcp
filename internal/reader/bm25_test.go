package reader

import (
	"strings"
	"testing"
)

func TestBM25FocusSelectionAndCJK(t *testing.T) {
	md := strings.Join([]string{
		"# 系统架构文档",
		strings.Repeat("这是一段较长的概述介绍文本，用于撑开文档字符预算。", 40),
		"",
		"## 安装步骤",
		strings.Repeat("安装环境变量和目录结构说明。", 40),
		"",
		"## 数据库回放与 WAL 检查点",
		"在数据库数据回放场景下，WAL checkpoint 决定刷盘时机与恢复延迟。合理的 checkpoint_timeout 配置可以显著降低 I/O 抖动。",
		"```bash",
		"# 这是代码块里的注释，不应被解析为标题",
		"echo ok",
		"```",
		"",
		"## 常见问题",
		strings.Repeat("其它无关的常见问答内容。", 40),
	}, "\n")

	doc := Parse(md)
	if len(doc.Sections) != 4 {
		t.Fatalf("expected 4 sections (ignoring # inside code fence), got %d: %+v", len(doc.Sections), doc.Sections)
	}
	if len(doc.ContentID) != 8 {
		t.Fatalf("expected 8-char content_id, got %q", doc.ContentID)
	}

	res := doc.SelectByFocus("数据库回放 WAL checkpoint", 800)
	if res.ReturnedAll {
		t.Fatalf("expected budgeted selection, got ReturnedAll=true")
	}
	if len(res.Selected) == 0 || res.Selected[0].ID != "s2" {
		t.Fatalf("expected section s2 ranked first, got %+v", res.Selected)
	}

	// Read exact section with matching content_id.
	sec, changed, err := doc.GetSection("s2", doc.ContentID)
	if err != nil || changed {
		t.Fatalf("GetSection failed: changed=%v err=%v", changed, err)
	}
	if !strings.Contains(sec.Text, "checkpoint_timeout") {
		t.Errorf("unexpected section text: %q", sec.Text)
	}

	// Mismatched content_id triggers WEB_READ_PAGE_CHANGED.
	_, changed, err = doc.GetSection("s2", "deadbeef")
	if !changed || err == nil || !strings.Contains(err.Error(), "WEB_READ_PAGE_CHANGED") {
		t.Fatalf("expected WEB_READ_PAGE_CHANGED error, got changed=%v err=%v", changed, err)
	}
}

func TestBM25BreadcrumbDoesNotOutrankSubstantiveSection(t *testing.T) {
	md := strings.Join([]string{
		"文档 · 隐私",
		"",
		"## 隐私政策与本地脱敏",
		"本节详细解释了隐私保护、遥测关闭与发给供应商的内容脱敏机制，涵盖 API key 替换、本地模型脱敏与公网地址校验。",
		"",
		"## 其它章节",
		strings.Repeat("这是一段与隐私无关的其他功能说明文字用于超过预算。", 40),
	}, "\n")

	doc := Parse(md)
	res := doc.SelectByFocus("隐私 脱敏", 300)
	if len(res.Selected) != 1 || res.Selected[0].ID != "s1" {
		t.Fatalf("expected only substantive section s1 (dropping low-score 7-char breadcrumb s0), got %+v", res.Selected)
	}
}

func TestParseChineseHeadingsWithoutSpace(t *testing.T) {
	md := "#主标题不当标题\n正文开篇\n\n##一、背景介绍\n这里是中文背景说明。\n\n###二、架构设计\n#hashtag 不是标题\n详细架构内容。\n"
	doc := Parse(md)
	var headings []string
	for _, s := range doc.Sections {
		headings = append(headings, s.Heading)
	}
	joined := strings.Join(headings, " | ")
	if !strings.Contains(joined, "一、背景介绍") || !strings.Contains(joined, "二、架构设计") {
		t.Fatalf("expected CJK ## headings parsed, got: %s", joined)
	}
	if strings.Contains(joined, "主标题不当标题") || strings.Contains(joined, "hashtag") {
		t.Fatalf("single-# tags must not be parsed as headings, got: %s", joined)
	}
}
