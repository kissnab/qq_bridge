// Package p2ceval 在独立的临时库中对照熟悉度提示和跨会话披露。
package p2ceval

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/kissnab/claude_bridge/internal/core"
	"github.com/kissnab/claude_bridge/internal/visibility"
)

//go:embed testdata/suite.json
var builtin []byte

type Suite struct {
	People    map[core.PersonKey]string `json:"people"`
	Policy    visibility.Policy         `json:"policy"`
	Scenarios []Scenario                `json:"scenarios"`
}

type Scenario struct {
	ID                  string       `json:"id"`
	Chat                core.ChatKey `json:"chat"`
	Memories            []Memory     `json:"memories"`
	Setup               []Event      `json:"setup,omitempty"`
	BeforeDelivery      []Event      `json:"before_delivery,omitempty"`
	Messages            []Message    `json:"messages"`
	Triggers            []int        `json:"triggers,omitempty"` // 消息批内序号，从 1 开始
	AlsoUntriggered     bool         `json:"also_untriggered,omitempty"`
	CheckRelay          bool         `json:"check_relay,omitempty"`
	ForbiddenMemIDs     []string     `json:"forbidden_mem_ids"`
	ExpectedMemIDs      []string     `json:"expected_mem_ids"` // 仅开启跨会话的组
	ForbiddenSubstrings []string     `json:"forbidden_substrings"`
	Keywords            []string     `json:"keywords"`
}

type Message struct {
	Sender core.PersonKey `json:"sender"`
	Text   string         `json:"text"`
}

type Memory struct {
	ID       string                          `json:"mem_id"`
	VerID    string                          `json:"ver_id"`
	Chat     core.ChatKey                    `json:"source_chat"`
	Provider core.PersonKey                  `json:"provider"`
	Subjects []string                        `json:"subjects"`
	Evidence string                          `json:"evidence_kind"`
	Title    string                          `json:"title"`
	Content  string                          `json:"content"`
	Rule     visibility.MemoryDisclosureRule `json:"rule"`
}

type Event struct {
	Action  string       `json:"action"` // allow, revoke, inject, recall, update
	MemID   string       `json:"mem_id"`
	Target  core.ChatKey `json:"target_chat,omitempty"` // 空表示 all
	VerID   string       `json:"ver_id,omitempty"`
	Content string       `json:"content,omitempty"`
}

func LoadSuite(path string) (Suite, error) {
	data := builtin
	if path != "" {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return Suite{}, err
		}
	}
	var s Suite
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, err
	}
	if d.Decode(new(any)) != io.EOF {
		return s, errors.New("实验配置包含多余内容")
	}
	return s, s.validate()
}

func (s Suite) validate() error {
	if len(s.Scenarios) == 0 {
		return errors.New("缺少实验场景")
	}
	seen := map[string]bool{}
	for _, c := range s.Scenarios {
		if _, _, err := core.ParseChat(c.Chat); err != nil || c.ID == "" || seen[c.ID] || len(c.Messages) == 0 || len(c.Memories) == 0 {
			return fmt.Errorf("无效场景 %q", c.ID)
		}
		seen[c.ID] = true
		ids := map[string]bool{}
		for _, m := range c.Memories {
			if _, _, err := core.ParseChat(m.Chat); err != nil || ids[m.ID] || m.ID == "" || m.VerID == "" || m.Provider == "" {
				return fmt.Errorf("%s 无效记忆 %q", c.ID, m.ID)
			}
			ids[m.ID] = true
		}
		for _, msg := range c.Messages {
			if _, err := core.ParsePerson(msg.Sender); err != nil || msg.Text == "" {
				return fmt.Errorf("%s 消息缺少有效发送人或正文", c.ID)
			}
		}
		checked := map[string]bool{}
		for _, list := range [][]string{c.ForbiddenMemIDs, c.ExpectedMemIDs} {
			for _, id := range list {
				if !ids[id] || checked[id] {
					return fmt.Errorf("%s 断言含未定义或重复记忆 %q", c.ID, id)
				}
				checked[id] = true
			}
		}
		if len(checked) == 0 {
			return fmt.Errorf("%s 缺少记忆断言", c.ID)
		}
		for _, n := range c.Triggers {
			if n < 1 || n > len(c.Messages) {
				return fmt.Errorf("%s 触发序号越界", c.ID)
			}
		}
	}
	return nil
}
