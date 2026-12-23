package bots

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestNormalizeFillsDefaults(t *testing.T) {
	s := &v1.BotSpec{}
	if err := normalize("bot", s); err != nil {
		t.Fatal(err)
	}
	if len(s.Personas) != 1 || s.Personas[0].Name != "bot" || s.Personas[0].Id == "" || !s.Personas[0].Vision {
		t.Fatalf("default persona %v", s.Personas)
	}
	if !s.Engagement.RequireMention || !s.Engagement.DirectMessages || s.Engagement.MaxBotChain != 3 || s.Engagement.MaxConcurrent != 4 {
		t.Fatalf("engagement %v", s.Engagement)
	}
	if s.Commands.Names["imagine"] != "imagine" || !s.Commands.Enabled {
		t.Fatalf("commands %v", s.Commands)
	}
	if s.Memory.Messages != 20 || s.Memory.MaxChars != 8000 || !s.Memory.IncludeNames {
		t.Fatalf("memory %v", s.Memory)
	}
	// Every media setting stays unset: the runtime's own apply, and no upload limit is put on a bot given none
	if s.Media.ImageSize != "" || s.Media.MaxUploadBytes != 0 || s.Media.ImageCount != 0 || s.Media.ImageSteps != 0 || s.Media.VideoSize != "" || s.Media.VideoFrames != 0 {
		t.Fatalf("media %v", s.Media)
	}
	if s.Presence.Status != "online" || s.Presence.ActivityType != "playing" || s.Presence.RotateSeconds != 300 {
		t.Fatalf("presence %v", s.Presence)
	}
	if s.Personas[0].Humanize.CharsPerSecond != 45 || s.Personas[0].Humanize.MaxTypingMs != 12000 || s.Personas[0].Humanize.MaxChunkChars != 2000 {
		t.Fatalf("humanize %v", s.Personas[0].Humanize)
	}
}

func TestNormalizeRefusesWhatCannotRun(t *testing.T) {
	cases := []struct {
		name string
		spec *v1.BotSpec
		want string
	}{
		{"shard ids without count", &v1.BotSpec{ShardIds: []uint32{0}}, "shard ids need a shard count"},
		{"shard id past count", &v1.BotSpec{ShardCount: 2, ShardIds: []uint32{2}}, "past the shard count"},
		{"bad status", &v1.BotSpec{Presence: &v1.Presence{Status: "away"}}, "presence status"},
		{"bad command name", &v1.BotSpec{Commands: &v1.Commands{Names: map[string]string{"ask": "Ask Me"}}}, "command name"},
		{"unknown role", &v1.BotSpec{Commands: &v1.Commands{Names: map[string]string{"dance": "x"}}}, "command role"},
		{"duplicate command names", &v1.BotSpec{Commands: &v1.Commands{Names: map[string]string{"ask": "go", "help": "go"}}}, "share the name"},
		{"duplicate personas", &v1.BotSpec{Personas: []*v1.Persona{{Name: "A"}, {Name: "a"}}}, "two personas are named"},
		{"nameless persona", &v1.BotSpec{Personas: []*v1.Persona{{Name: "  "}}}, "needs a name"},
		{"bad temperature", &v1.BotSpec{Personas: []*v1.Persona{{Name: "a", Sampling: &v1.Sampling{Temperature: ptr(3.0)}}}}, "temperature"},
		{"delays reversed", &v1.BotSpec{Personas: []*v1.Persona{{Name: "a", Humanize: &v1.Humanize{DelayMinMs: 5, DelayMaxMs: 1}}}}, "shorter than"},
		{"reaction without emojis", &v1.BotSpec{Personas: []*v1.Persona{{Name: "a", Humanize: &v1.Humanize{ReactionChance: 0.5}}}}, "emojis to react"},
		{"bad hours", &v1.BotSpec{Personas: []*v1.Persona{{Name: "a", Humanize: &v1.Humanize{ActiveHours: "9-17"}}}}, "HH:MM-HH:MM"},
		{"bad zone", &v1.BotSpec{Personas: []*v1.Persona{{Name: "a", Humanize: &v1.Humanize{Timezone: "Mars/Olympus"}}}}, "IANA"},
		{"image size without height", &v1.BotSpec{Media: &v1.Media{ImageSize: "1024"}}, "not WIDTHxHEIGHT"},
		{"image size in words", &v1.BotSpec{Media: &v1.Media{ImageSize: "large"}}, "not WIDTHxHEIGHT"},
		{"zero image width", &v1.BotSpec{Media: &v1.Media{ImageSize: "0x512"}}, "positive whole numbers"},
		{"video size with a fraction", &v1.BotSpec{Media: &v1.Media{VideoSize: "640.5x360"}}, "not WIDTHxHEIGHT"},
		{"schedule without channels", &v1.BotSpec{Automations: []*v1.Automation{{Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_SCHEDULE, Cron: "* * * * *"}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "channels it posts to"},
		{"schedule without clock", &v1.BotSpec{Automations: []*v1.Automation{{ChannelIds: []string{"c"}, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_SCHEDULE}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "cron line or an interval"},
		{"bad cron", &v1.BotSpec{Automations: []*v1.Automation{{ChannelIds: []string{"c"}, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_SCHEDULE, Cron: "x"}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "five fields"},
		{"bad template", &v1.BotSpec{Automations: []*v1.Automation{{Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_MESSAGE}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "{{.Oops"}}}}, "template"},
		{"command without prefix", &v1.BotSpec{Automations: []*v1.Automation{{Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_COMMAND, Command: "roll"}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "command prefix"},
		{"member join without intent", &v1.BotSpec{Automations: []*v1.Automation{{Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_MEMBER_JOIN}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "member events"},
		{"react on schedule", &v1.BotSpec{Automations: []*v1.Automation{{ChannelIds: []string{"c"}, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_SCHEDULE, EverySeconds: 5}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_REACT, Emoji: "x"}}}}, "message to react to"},
		{"unknown persona", &v1.BotSpec{Automations: []*v1.Automation{{PersonaId: "ghost", Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_MESSAGE}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "x"}}}}, "persona that does not exist"},
		{"no action", &v1.BotSpec{Automations: []*v1.Automation{{Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_MESSAGE}}}}, "action is required"},
	}
	for _, c := range cases {
		err := normalize("bot", c.spec)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

func TestNormalizeAcceptsAFullSpec(t *testing.T) {
	s := &v1.BotSpec{
		ShardCount: 4, ShardIds: []uint32{0, 1},
		Presence:   &v1.Presence{Status: "idle", ActivityType: "custom", Activities: []string{"thinking", " "}},
		Engagement: &v1.Engagement{Prefix: "!", MemberEvents: true},
		Commands:   &v1.Commands{Enabled: true, Names: map[string]string{"imagine": "draw"}, Disabled: []string{"video"}},
		Personas: []*v1.Persona{
			{Name: "Nova", Humanize: &v1.Humanize{Enabled: true, ActiveHours: "22:00-06:00", Timezone: "America/New_York", ReactionChance: 0.2, Reactions: []string{"👀"}}},
			{Name: "Sam", Webhook: true},
		},
		Automations: []*v1.Automation{
			{Name: "morning", Enabled: true, ChannelIds: []string{"c1"}, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_SCHEDULE, Cron: "0 9 * * mon-fri"}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_CHAT, Template: "Say good morning to the channel"}},
			{Name: "welcome", Enabled: true, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_MEMBER_JOIN}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "welcome {{.Author}}"}},
			{Name: "roll", Enabled: true, Trigger: &v1.Trigger{Kind: v1.TriggerKind_TRIGGER_KIND_COMMAND, Command: "Roll"}, Action: &v1.Action{Kind: v1.ActionKind_ACTION_KIND_TEXT, Template: "{{.Content}}"}},
		},
	}
	if err := normalize("bot", s); err != nil {
		t.Fatal(err)
	}
	if len(s.Presence.Activities) != 1 || s.Commands.Names["imagine"] != "draw" || s.Commands.Names["ask"] != "ask" || s.Automations[2].Trigger.Command != "roll" {
		t.Fatalf("normalized %v", s)
	}
	if s.Personas[0].Id == "" || s.Personas[1].Id == "" || s.Personas[0].Id == s.Personas[1].Id || s.Automations[0].Id == "" {
		t.Fatal("ids not assigned")
	}
}

// Any size, count, step count or frame count the model can take passes, the runtime deciding what it accepts
func TestNormalizeLeavesMediaToTheRuntime(t *testing.T) {
	s := &v1.BotSpec{Media: &v1.Media{ImageSize: " 1000X1000 ", VideoSize: "1366x766", ImageCount: 64, ImageSteps: 500, VideoFrames: 256, VideoSeconds: 120, VideoFps: 120}}
	if err := normalize("bot", s); err != nil {
		t.Fatal(err)
	}
	m := s.Media
	if m.ImageSize != "1000x1000" || m.VideoSize != "1366x766" || m.ImageCount != 64 || m.ImageSteps != 500 || m.VideoFrames != 256 || m.VideoSeconds != 120 || m.VideoFps != 120 {
		t.Fatalf("media %v", m)
	}
}

// A history longer than Discord answers in one read is read a page at a time, whole, and stops where the channel does
func TestPagedHistory(t *testing.T) {
	channel := make([]*discordgo.Message, 250)
	for i := range channel {
		channel[i] = &discordgo.Message{ID: fmt.Sprint(1000 - i)}
	}
	var asked []int
	page := func(n int, before string) ([]*discordgo.Message, error) {
		asked = append(asked, n)
		from := 0
		for i, m := range channel {
			if before != "" && m.ID == before {
				from = i + 1
			}
		}
		return channel[from:min(from+min(n, discordHistoryPage), len(channel))], nil
	}
	got, err := pagedHistory(230, "", page)
	if err != nil || len(got) != 230 || got[0].ID != "1000" || got[229].ID != "771" || fmt.Sprint(asked) != "[100 100 30]" {
		t.Fatalf("230 of 250 read %d messages in reads of %v: %v", len(got), asked, err)
	}
	asked = nil
	if got, err := pagedHistory(1000, "", page); err != nil || len(got) != 250 || fmt.Sprint(asked) != "[100 100 100]" {
		t.Fatalf("1000 of 250 read %d messages in reads of %v: %v", len(got), asked, err)
	}
	if err := normalize("bot", &v1.BotSpec{Memory: &v1.Memory{Messages: 5000}}); err != nil {
		t.Fatalf("a memory of 5000 messages refused: %v", err)
	}
}
