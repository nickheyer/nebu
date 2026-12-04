package triage

import "strings"

// Failures audiocpp_server stops on.
type AudioCpp struct{}

func (AudioCpp) ID() string          { return "audiocpp" }
func (AudioCpp) Description() string { return "Failure patterns of audio.cpp's server" }

func (AudioCpp) Rules() []Rule {
	return []Rule{
		{
			ID:      "family-unset",
			Summary: "audio.cpp requires a model family, but none was specified or detected",
			Hint:    "set family",
			Match:   anyOf("creating a server model requires --model and --family"),
		},
		{
			ID:      "family-mismatch",
			Summary: "The model family is ${family}; the launch selected ${asked}",
			Hint:    "clear family, or set it to ${family}",
			Match: func(line string) (map[string]string, bool) {
				family, ok := quotedAfter(line, "GGUF embeds model spec for family '", "'")
				asked, named := quotedAfter(line, "', not '", "'")
				if !ok || !named {
					return nil, false
				}
				return map[string]string{"family": family, "asked": asked}, true
			},
		},
		{
			ID:      "backend-missing",
			Summary: "this install of audio.cpp was not built with the ${backend} backend",
			Hint:    "set backend to one this install lists, or install a build that has ${backend}",
			Match: func(line string) (map[string]string, bool) {
				i := strings.Index(line, " backend requested but it is not registered in this build")
				if i < 0 {
					return nil, false
				}
				words := strings.Fields(line[:i])
				if len(words) == 0 {
					return nil, false
				}
				return map[string]string{"backend": words[len(words)-1]}, true
			},
		},
		{
			ID:      "task-unknown",
			Summary: "audio.cpp does not support task ${task}",
			Hint:    "set task to ${takes}",
			Match: func(line string) (map[string]string, bool) {
				task, ok := quotedAfter(line, "unsupported task: ", " (expected ")
				takes, listed := quotedAfter(line, " (expected ", ")")
				if !ok || !listed {
					return nil, false
				}
				return map[string]string{"task": task, "takes": takes}, true
			},
		},
		{
			ID:      "spec-missing",
			Summary: "the GGUF carries no package spec and the server found none for its family",
			Hint:    "add --model-spec-override to the extra arguments with the family specification path",
			Match:   anyOf("does not embed an audio.cpp model spec", "GGUF has no embedded model spec for family", "model contract spec not found for family", "embeds a legacy model spec"),
		},
		{
			ID:      "directory-ambiguous",
			Summary: "the model directory contains multiple GGUF files",
			Hint:    "disable directory loading to use the selected model file",
			Match:   allOf("model directory contains ", " GGUF files"),
		},
		{
			ID:      "package-file-missing",
			Summary: "the model package is missing the required file ${file}",
			Hint:    "pull ${file} from the model's repository",
			Match: func(line string) (map[string]string, bool) {
				file, ok := quotedAfter(line, "missing model package file '", "'")
				return map[string]string{"file": file}, ok
			},
		},
		{
			ID:      "missing-file",
			Summary: "the model file is missing from its launch path",
			Hint:    "run nebu store verify and pull the model again",
			Match:   anyOf("model path does not exist: "),
		},
		{
			ID:      "port-in-use",
			Summary: "the port is taken",
			Hint:    "free the port or rerun the model to use another port",
			Match:   anyOf("could not bind "),
		},
	}
}
