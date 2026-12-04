package triage

// Failures nebu hear prints.
type Hear struct{}

func (Hear) ID() string          { return "nebu-hear" }
func (Hear) Description() string { return "Failure patterns of nebu's own transcription" }

func (Hear) Rules() []Rule {
	return []Rule{
		{
			ID:      "library-unopened",
			Summary: "ONNX Runtime's library could not be opened",
			Hint:    "the install's path must be the shared library itself, release 1.23 or later",
			Match:   anyOf("failed to load library", "failed to initialize API", "unsupported API version"),
		},
		{
			ID:      "graph-missing",
			Summary: "the stored model lacks a file the engine loads",
			Hint:    "a model is a NeMo ONNX export: preprocessor, encoder and decoder graphs with vocab.txt and config.json in one directory",
			Match:   anyOf("holds no ", "lists no vocabulary", "vocab.txt: no such file"),
		},
		{
			ID:      "graph-unread",
			Summary: "ONNX Runtime could not load one of the model's graphs",
			Hint:    "this line names the graph and the runtime's error",
			Match:   anyOf("load nemo", "load encoder", "load decoder_joint"),
		},
	}
}
