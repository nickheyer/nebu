package speech

import (
	"slices"
	"strings"
)

// Family of a speech checkpoint whose config names no type.
const Unknown = "speech"

// Hub tasks whose models answer in audio.
var tasks = []string{"text-to-speech", "text-to-audio", "audio-to-audio"}

func Tasks() []string { return slices.Clone(tasks) }

// Whether a hub task answers in audio.
func Task(task string) bool {
	return slices.Contains(tasks, strings.ToLower(strings.TrimSpace(task)))
}

// Whether a source files a repository as a speech model, by its task or a task among its tags.
func Filed(task string, tags []string) bool {
	return Task(task) || slices.ContainsFunc(tags, Task)
}

// Hub tasks whose models transcribe audio to text.
var hearingTasks = []string{"automatic-speech-recognition"}

func HearingTasks() []string { return slices.Clone(hearingTasks) }

// Whether a hub task transcribes audio to text.
func HearingTask(task string) bool {
	return slices.Contains(hearingTasks, strings.ToLower(strings.TrimSpace(task)))
}

// Whether a source files a repository as a transcription model, by its task or a task among its tags.
func FiledHearing(task string, tags []string) bool {
	return HearingTask(task) || slices.ContainsFunc(tags, HearingTask)
}
