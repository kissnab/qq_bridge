package reflect

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/memory"
	"github.com/kissnab/claude_bridge/internal/store"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

func TestSummaryMemoryPublication(t *testing.T) {
	s, f, r := summaryFixture(t, 300_000)
	s.Config.Reflect.SummaryExtractMemories = true
	ctx := t.Context()
	addSummarySession(t, s, "extract")
	seq := get[store.Message](t, s, "chat=?", core.GroupChat(1)).Seq
	other := message(t, s, core.GroupChat(2), "不在摘要内", f.now)
	r.text = fmt.Sprintf(`{"summary":"近况","memories":[
		{"source_seqs":"错误类型"},
		{"category":"event","evidence_kind":"event","title":"串源","content":"不得采纳","source_seqs":[%[1]d,%[2]d]},
		{"category":"fact","evidence_kind":"self_report","title":" 纸船 ","content":"蓝色纸船","tier":"temporary","ttl_days":100,"disclosure_level":"shared_open","shared_content":"外传","approved_by_provider":true,"subjects":["bad"],"source_seqs":[%[1]d,%[1]d]},
		{"category":"event","evidence_kind":"event","title":"纸 船","content":"标题重复","source_seqs":[%[1]d]},
		{"category":"habit","evidence_kind":"playful","title":"周末","content":"周末散步","disclosure_level":"strict_private","source_seqs":[%[1]d]},
		{"category":"event","evidence_kind":"event","title":"超限","content":"第三条","source_seqs":[%[1]d]}]}`, seq, other)
	check(t, s.Summarize(ctx, "extract"))
	ep := get[store.EpisodeVersion](t, s, "ses_id=?", "extract")
	rows, err := store.List[store.MemoryVersion](ctx, s.DB, "", 0, "bat_id=?", ep.BatID)
	check(t, err)
	if len(rows) != 2 || r.calls != 1 {
		t.Fatal(rows, r.calls)
	}
	for _, v := range rows {
		m := get[store.Memory](t, s, "mem_id=?", v.MemID)
		if m.VerID != v.VerID || m.SourceChat != ep.Chat || m.Visibility != "group" || m.Provider != core.QQPerson(12345) ||
			m.ApprovedByProvider || m.SharedContent != "" || m.Tier != v.Tier || m.ExpiresAt != v.ExpiresAt {
			t.Fatal(m, v)
		}
		switch m.Title {
		case "纸船":
			if m.DisclosureLevel != "chat_local" || m.Tier != "temporary" || m.ExpiresAt != core.Millis(f.now.Add(90*24*time.Hour)) ||
				len(m.Subjects) != 1 || m.Subjects[0] != "qq:12345" || m.Confidence != 0.65 {
				t.Fatal(m)
			}
		case "周末":
			if m.DisclosureLevel != "strict_private" || m.Confidence != 0.5 || m.Tier != "permanent" {
				t.Fatal(m)
			}
		default:
			t.Fatal(m)
		}
		links, err := store.List[store.SourceLink](ctx, s.DB, "", 0, "owner_type='memory_ver' AND owner_id=?", v.VerID)
		check(t, err)
		if len(links) != 1 || links[0].SourceRef != fmt.Sprint(seq) || links[0].SourceChat != ep.Chat || links[0].SourceType != "message" {
			t.Fatal(links)
		}
		get[store.EntityHead](t, s, "entity_type='memory' AND entity_id=? AND ver_id=?", v.MemID, v.VerID)
		get[store.EntityPublish](t, s, "entity_type='memory' AND bat_id=? AND ver_id=?", ep.BatID, v.VerID)
		res, err := s.Memory.Search(ctx, memory.SearchRequest{Query: m.Title, Audience: visibility.Audience{Kind: "group", Chat: ep.Chat}})
		check(t, err)
		if len(res.Hits) != 1 || res.Hits[0].Memory.MemID != m.MemID {
			t.Fatal(res)
		}
	}
	d := get[store.Decision](t, s, "subject_id=? AND reason_code='EPISODE_MEM_EXTRACTED'", ep.SesID)
	if len(d.Detail) != 2 || strings.Contains(fmt.Sprint(d.Detail), "纸船") {
		t.Fatal(d)
	}
	addSummarySession(t, s, "repeat")
	src, err := store.EpisodeSources(ctx, s.DB, "repeat")
	check(t, err)
	if len(src) != 1 {
		t.Fatal(src)
	}
	r.text = fmt.Sprintf(`{"summary":"再次聊起","memories":[{"category":"event","evidence_kind":"event","title":"新标题","content":"蓝色 纸船","source_seqs":[%d]}]}`, src[0].Seq)
	check(t, s.Summarize(ctx, "repeat"))
	get[store.Episode](t, s, "ses_id='repeat'")
	get[store.Decision](t, s, "subject_id='repeat' AND reason_code='EPISODE_MEM_SKIPPED'")
}

func TestSummaryMemoryInvalidKeepsEpisode(t *testing.T) {
	s, _, r := summaryFixture(t, 300_000)
	for i, raw := range []string{
		`{"summary":"摘要","memories":[{"category":"event","evidence_kind":"event","title":"关闭","content":"关闭提取","source_seqs":[1]}]}`,
		`{"summary":"摘要"}`, `{"summary":"摘要","memories":null}`, `{"summary":"摘要","memories":[]}`,
		`{"summary":"摘要","memories":"bad"}`, `{"summary":"摘要","memories":[{"title":`,
		`{"summary":"摘要","memories":[false,{"category":"event","evidence_kind":"event","title":"伪造","content":"不存在","source_seqs":[999999]}]}`,
	} {
		id := fmt.Sprintf("bad%d", i)
		addSummarySession(t, s, id)
		s.Config.Reflect.SummaryExtractMemories = i != 0
		r.text = raw
		check(t, s.Summarize(t.Context(), id))
		get[store.Episode](t, s, "ses_id=?", id)
		n, err := store.Count[store.Decision](t.Context(), s.DB, "subject_id=? AND reason_code='EPISODE_MEM_SKIPPED'", id)
		check(t, err)
		var want int64
		if i >= 4 {
			want = 1
		}
		if n != want || r.calls != i+1 {
			t.Fatal(id, n, r.calls)
		}
	}
	n, err := store.Count[store.Memory](t.Context(), s.DB, "deleted=0")
	check(t, err)
	if n != 0 {
		t.Fatal(n)
	}
}

func TestSummaryPrivateEvidence(t *testing.T) {
	ep := store.EpisodeVersion{Chat: core.PrivateChat(7)}
	src := map[int64]store.EpisodeSource{1: {FromSelf: true}, 2: {Sender: "qq:7"}}
	c := summaryCandidate{Category: "fact", EvidenceKind: "self_report", Title: "私聊", Content: "只在这里", SourceSeqs: []int64{1}}
	if _, links := c.version(ep, src); len(links) != 0 {
		t.Fatal(links)
	}
	c.SourceSeqs = append(c.SourceSeqs, 2)
	v, links := c.version(ep, src)
	if len(links) != 2 || v.Visibility != "private" || v.Provider != "qq:7" || links[0].Visibility != "private" {
		t.Fatal(v, links)
	}
}
