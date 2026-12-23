package runtimes

import (
	"encoding/json"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestSpeechBodyUsesListedLanguageVocabulary(t *testing.T) {
	for _, tc := range []struct {
		names       []string
		input, want string
	}{
		{[]string{"english", "french"}, "en", "english"},
		{[]string{"english", "french"}, "fr-CA", "french"},
		{[]string{"en", "fr"}, "en", "en"},
		{[]string{"french"}, "en", "en"},
		{nil, "en", "en"},
	} {
		raw, _ := json.Marshal(tc.input)
		fields := map[string]json.RawMessage{"language": raw}
		traits := &SpeechTraits{Languages: tc.names}
		var got string
		_ = json.Unmarshal(traits.Body(fields)["language"], &got)
		if got != tc.want {
			t.Fatalf("%v: %s became %s, want %s", tc.names, tc.input, got, tc.want)
		}
		if string(fields["language"]) != string(raw) {
			t.Fatal("changed caller's request")
		}
	}
}

func TestReadVoices(t *testing.T) {
	for name, body := range map[string]string{
		"names":    `["a","b","a"]`,
		"voices":   `{"voices":["a",{"name":"b"}]}`,
		"data":     `{"data":[{"id":"a","name":"A"},{"voice_id":"b"}]}`,
		"speakers": `{"speakers":[{"id":"a","label":"A","language":"en"},{"id":"b"}]}`,
	} {
		got := ReadVoices([]byte(body))
		if len(got) != 2 || got[0].GetName() != "a" || got[1].GetName() != "b" || got[1].GetLabel() == "" {
			t.Fatalf("%s: %v", name, got)
		}
	}
	if got := ReadVoices([]byte(`{"speakers":[{"id":"a","label":"A","language":"en"}]}`)); got[0].GetLabel() != "A" || got[0].GetLanguage() != "en" {
		t.Fatalf("label and language: %v", got)
	}
	if ReadVoices([]byte(`not json`)) != nil {
		t.Fatal("an unreadable listing lists nothing")
	}
}

func TestVoicesAtKeepsKnownVoices(t *testing.T) {
	traits := &SpeechTraits{Voices: []*v1.ModelVoice{{Name: "a"}}}
	VoicesAt("/v").Read([]byte(`{"voices":[]}`), traits)
	VoicesAt("/v").Read([]byte(`{"voices":["a","b"]}`), traits)
	if len(traits.Voices) != 2 || traits.Voices[0].GetName() != "a" || traits.Voices[1].GetName() != "b" {
		t.Fatalf("voices %v", traits.Voices)
	}
}

const speechSchema = `{"paths":{"/v1/audio/speech":{"post":{"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Req"}}}}}}},
"components":{"schemas":{"Req":{"properties":{
 "input":{"type":"string"},
 "max_new_tokens":{"anyOf":[{"type":"integer","minimum":1,"maximum":4096},{"type":"null"}],"title":"Max New Tokens","description":"cap"},
 "task_type":{"anyOf":[{"$ref":"#/components/schemas/Task"},{"type":"null"}]},
 "watermarking":{"type":"boolean","default":true},
 "speed":{"type":"number","default":1,"minimum":0.25,"maximum":4},
 "references":{"type":"array"}}},
 "Task":{"type":"string","enum":["Base","VoiceDesign"]}}}}`

func TestSchemaSettingsBecomeMembers(t *testing.T) {
	traits := &SpeechTraits{Params: []*v1.Param{{Name: "speed"}}}
	SchemaAt("/openapi.json").Read([]byte(speechSchema), traits)
	byName := map[string]*v1.Param{}
	for _, p := range traits.Params {
		byName[p.GetName()] = p
	}
	if len(traits.Params) != 4 || byName["input"] != nil || byName["references"] != nil {
		t.Fatalf("params %v", traits.Params)
	}
	if p := byName["max_new_tokens"]; p.GetType() != v1.ParamType_PARAM_TYPE_INT || p.GetMin() != 1 || p.GetMax() != 4096 || p.GetLabel() != "Max New Tokens" {
		t.Fatalf("max_new_tokens %v", p)
	}
	if p := byName["task_type"]; p.GetType() != v1.ParamType_PARAM_TYPE_STRING || len(p.GetChoices()) != 2 {
		t.Fatalf("task_type %v", p)
	}
	if p := byName["watermarking"]; p.GetType() != v1.ParamType_PARAM_TYPE_BOOL || p.GetDefault() != "true" {
		t.Fatalf("watermarking %v", p)
	}
	// A setting the schema names goes on the request itself, any other stays in extra_params
	body := traits.Body(map[string]json.RawMessage{"input": json.RawMessage(`"hi"`), "extra_params": json.RawMessage(`{"max_new_tokens":64,"temperature":0.5}`)})
	if string(body["max_new_tokens"]) != "64" || string(body["extra_params"]) != `{"temperature":0.5}` {
		t.Fatalf("body %s", body)
	}
}

func TestInstallSpeechReadsTheRequestModel(t *testing.T) {
	schema := `{"$defs":{"Ref":{"properties":{"text":{"type":"string"}},"type":"object"}},"properties":{"input":{"type":"string"},` +
		`"references":{"anyOf":[{"items":{"$ref":"#/$defs/Ref"},"type":"array"},{"type":"null"}]},` +
		`"top_k":{"anyOf":[{"type":"integer","minimum":0},{"type":"null"}],"default":null,"title":"Top K"},` +
		`"temperature":{"anyOf":[{"type":"number"},{"type":"null"}],"default":null}}}`
	fact, ok := jsonLine("a warning\n" + schema + "\n")
	if !ok {
		t.Fatal("the schema line is the fact")
	}
	traits := &SpeechTraits{}
	SGLangOmni{}.InstallSpeech(&v1.Install{Facts: map[string]string{factSGLSpeech: fact}}, traits)
	if len(traits.Params) != 2 || traits.Params[0].GetName() != "temperature" || traits.Params[1].GetType() != v1.ParamType_PARAM_TYPE_INT || traits.Params[1].GetLabel() != "Top K" {
		t.Fatalf("params %v", traits.Params)
	}
	SGLangOmni{}.InstallSpeech(&v1.Install{}, traits)
	if len(traits.Params) != 2 {
		t.Fatalf("an install with no fact adds nothing: %v", traits.Params)
	}
}

func TestSupportedTasksInEitherForm(t *testing.T) {
	for line, want := range map[string]string{
		"[api_server.py:1041] Supported tasks: {'speech'}":              "speech",
		"[entry.py:135] Supported tasks: ('generate', 'transcription')": "generate,transcription",
	} {
		if got, ok := vllmTasks([]string{line}); !ok || got != want {
			t.Fatalf("%s: %q", line, got)
		}
	}
}
