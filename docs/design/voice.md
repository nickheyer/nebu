# Voice

Speech as a kind of model nebu pulls, plans, launches and routes like any other, voices as records nebu keeps, and a conversation spoken both ways: audio in, a transcript, a prompt, an answer, audio out, streamed and interruptible.

The case it is for: someone reads the card of `k2-fsa/OmniVoice` in Discover, a card showing nothing but PyTorch. They pull it, launch it into a slot, clone their own voice from ten seconds of audio, hear every chat answer in it as it is written, and then stop typing and talk.

## What was found

Read from the model's repository and vLLM-Omni's, then measured on this host: an RTX 3080 Ti, vLLM-Omni 0.32.0 serving `k2-fsa/OmniVoice`. The notes of that run are in `~/.cache/nebu-voice-lab/NOTES.md`.

- **The card shows PyTorch alone because the model's own repository serves nothing.** It ships a Python call, three command line tools and a Gradio demo. No HTTP API, no export, no streaming: `generate()` returns whole clips.
- **vLLM-Omni serves it.** The vLLM project's own extension (`vllm serve <model> --omni`) registers 77 architectures, OmniVoice among about thirty speech families (Qwen3-TTS, CosyVoice3, Chatterbox, Higgs Audio, VoxCPM2, IndexTTS-2, Fish Speech S2, MOSS-TTS, Voxtral TTS and more) and the omni chat models (Qwen3-Omni, MiniCPM-o), behind one `/v1/audio/speech` shaped like OpenAI's with `ref_audio`, `ref_text`, `language`, `instructions`, `seed` and `extra_params` beside it. Releases track vLLM's even minors: 0.32.0 runs on vLLM 0.32.0, Python 3.11 to 3.13. It installed first try in 73 seconds and was healthy 31 seconds after launch, holding 5.5 GiB.
- **llama.cpp and SGLang serve none of it.** The llama-server build on this host lists no vocoder flag.
- **It is fast.** A 59 character sentence, 3.5 seconds of audio, took 0.7 seconds at 32 steps, 0.35 at 16 and 0.19 at 8. Batching bought nothing: three at once took as long as three in a row, and all three finished together.
- **It does not stream, and does not say so.** `stream` and `stream_format` are taken and ignored: the answer is the whole clip with its length set. Nothing can be learned from a refusal that never comes.
- **It does not cut a long text.** The whole input is one sequence. Speech is clean through about 720 characters, slips at 850, and past 1,000 is no longer words. Memory goes first: 500 characters take a quarter GiB, 2,000 took 15 seconds and 3.2 GiB, which the server then keeps, and 8,000 ran the card out of memory.
- **Two failures in a row end it.** After two failed executions the server answers its health as unhealthy until it is restarted. A text too long is not one failed request: sent twice, it takes the model down for everyone. So does a step count of zero.
- **A voice is "default" or a 400.** It has no named voices, and every OpenAI client must send one.
- **A design is a list, not a description.** `instructions` takes the model's own vocabulary joined by commas and refuses prose, naming the nearest word it knows.
- **A clip needs its words.** Sent without `ref_text` the server reaches for Whisper on the hub, and offline it refuses. A clip is used whole, however long.
- **Bare samples say nothing of themselves.** `pcm` is 24 kHz mono with no header naming the rate.
- **A request with a seed** gives the same audio every time. A voice does not depend on one to sound the same twice: a clip does that.
- **A request whose caller left** runs to its end all the same, unless the server is launched to work a step at a time.
- **The gateway already takes the requests.** `/v1/audio/speech` and `/v1/audio/transcriptions` route by model and pass through (`gateway/http.go`). The chat page already records, dictates, attaches audio and reads answers aloud through a route with the `speech` capability (`chat/voice.svelte.ts`). No runtime reported that capability, so the page fell back to the browser's voice every time.
- **The weights are CC-BY-NC**, the audio tokenizer under Boson's community license. nebu shows a model's license where it shows its card and does not gate on it.

What follows from the measurements is the second half of this design: the gateway, not the runtime, decides how much text a model sees at once.

## Shape

Speech is not a runtime. It is four things nebu already has a place for:

| What | Where it lives | Like |
|---|---|---|
| A kind of model | `ModelKind`, the descriptor, the catalog's Kind column | Diffusion |
| Something a launch says it serves | `SpeechServer`, the route's `capabilities` | Transcription, `img_gen` |
| A kind of request the gateway shapes | `chat.Speech`, an exchange stage | Images and video in `media.go` |
| A protocol the gateway answers itself when the runtime cannot | `/v1/realtime` over three routes | Tool calls a template cannot make (`chat.Emulate`) |

So nothing here belongs to OmniVoice or to vLLM-Omni. An engine arrives one of three ways, and the gateway treats all three alike:

- **Managed.** A runtime nebu installs and launches. `vllm-omni` is the first.
- **Attached.** Any server that answers `/v1/audio/speech`, joined to a pool by its address, the pool saying `speech` among what it serves (`nebu pools put tts --static HOST:PORT --modality speech`). One that transcribes says `transcription`. A pool that names a runtime nebu knows is cut and cloned for as that runtime's launches are.
- **Relayed.** A provider's speech model through `relay-openai`.

```
            /v1/audio/speech        /v1/audio/transcriptions       /v1/realtime (WebSocket)
                    │                          │                            │
              ┌─────┴──────┐                   │              ┌─────────────┴─────────────┐
              │ speech     │                   │              │ session                    │
              │ voices     │                   │              │ listen ─► think ─► speak   │
              │ segments   │                   │              │ turns, barge-in, truncate  │
              └─────┬──────┘                   │              └──┬─────────┬─────────┬────┘
                    │                          │                 │         │         │
                    ▼                          ▼                 ▼         ▼         ▼
              director ─► pool ─► endpoint  (the same exchange, trace, limits and mesh for every leg)
                    │                          │                           │
              vllm-omni, attached, relay   vLLM, llama.cpp, relay     any chat route
```

A realtime session makes no upstream call of its own. Each leg is a request the gateway could have been sent by anyone, so it is scheduled, limited, traced, forwarded across the mesh and billed to a credential exactly as one is.

## What it reuses

| Need | Already there |
|---|---|
| Routing a speech or transcription request by model | `exchange.run`, `bodyModel`, `passthrough` |
| Telling a route's abilities to clients | `capabilities` in `/v1/models` |
| A venv runtime built from wheels, probed for facts | The `vllm` recipe and `VLLM.Probes` |
| Installs of one runtime side by side | `installs`, by build |
| A launch directory assembled from several stored groups | `Store.PreparedDir`, as `sdcpp` links its parts |
| Pulling what a model needs beside its weights | Blueprint companions in `pull`, unless `alone` |
| Blobs owned by an account | `chat_files` rows over the content store |
| Requests made in process, traced like any other | `Gateway.Client(origin)` |
| A WebSocket library | `gorilla/websocket`, in `go.mod` for Discord |
| Recording, dictation, voice messages, read aloud | `voice.svelte.ts`, `Chat.svelte` |
| Stripping markdown before speaking | `speakable` in `voice.svelte.ts`, ported to Go for the gateway |
| The conversation, its turns and its saved thread | `ChatSession`, `ChatService` |
| A fake engine for tests without a GPU | `cmd/nebu-stub`, `pkg/stub` |

## Catalog

### The kind

`MODEL_KIND_SPEECH`: a model that answers in audio. `MODEL_KIND_TRANSCRIPTION`: a model that transcribes audio to text. They are kinds apart: a runtime says which of them it serves (`runtimes.Kinds`), a model is listed with the runtimes of its kind, and a model that is both names both (`Descriptor.kinds`) and is listed with the runtimes of either. A language model that hears as it chats stays a language model.

- **In search**, a hit is speech by its task (`text-to-speech`, `text-to-audio`, `audio-to-audio`), or as an `any-to-any` model tagged with one, and transcription by its task (`automatic-speech-recognition`). One filed under both is both. `sources.Kind`, `sources.HitKinds`.
- **In a descriptor**, a checkpoint is speech when its config holds a key only a model that answers in audio has (`num_audio_codebook`, `talker_config`, `vocoder_config` and their like), or its type or class says text to speech (`pkg/speech/detect.go`). A type that says speech to text, CTC or Whisper is never speech: it is a transcription model.
- **By its repository**, weights that say nothing of themselves (torch checkpoints, bare graphs) are speech when their source files the repository under a speech task, and a transcription model when it files the repository under transcription.
- **By its header**, a file whose architecture a runtime names as its own is what that runtime reads of the header (`runtimes.HeaderKinder`: audio.cpp reads the tasks of the spec a GGUF carries), else that runtime's kind (`runtimes.ArchLoader`, `Registry.ArchKinds`).

There is no table of models. The descriptor keeps the config's model type as a label.

### Asking a catalog for a kind

A runtime filter becomes the formats and kind the runtime serves. A catalog that filters by task is asked by the kind's tasks (`sources.KindTasks`), one listing per task merged by the sort (`hubStreams`). A runtime may also name the task and tags its models carry (`runtimes.Catalogued`), which is how the catalog lists only what nebu's own transcription decodes. The Library facet is sent as a tag, since the hub reads no `library` parameter.

### Parts

A speech server loads a repository as it was published, so a launch lays out every stored file of the repository where the repository had it (`repoLayout`).

- A runtime that knows which files its server loads beside the one it is given names them (`runtimes.Besider`): `audiocpp` the rest of the smallest package of the install's catalog that holds the file, or for a checkpoint in a repository no package is published in, the files the family listed under the repository's name reads from a model of the file's format (`sources` in its spec). The weight groups holding those files are the checkpoint's parts, and those are the required ones.
- For a model whose runtime loads its repository as published and names no files (`Registry.LoadsParts`), every weight group at or below the checkpoint's directory is a part, none of them required. A part is stored as a component that remembers its checkpoint.
- `Inspect` lists the parts. `Pull` brings them with the checkpoint unless `alone`, with the files at or below it that belong to no weight group.
- A file the server wants and does not find is the server's to say. `nebu pull --file` adds one.

## What a route takes

A runtime says what its server's speech endpoint takes (`runtimes.SpeechTraits`): whether it reads a clip, instructions, a language, a seed and extra params, the formats it encodes, and how a request is written for it (`Wire`, `Members`). What depends on the model is read, never listed in nebu:

| Read from | What |
|---|---|
| The running server (`SpeechTraits.Queries`) | Voices from its voices listing. Settings from vLLM-Omni's OpenAPI schema. Languages where it lists them |
| The model's own files | audio.cpp's spec in the GGUF header: voices, languages, request options. A llama.cpp projector's header: whether it writes audio and hears |
| The install | vLLM-Omni's deploy config for the model: its default sampling params become settings. SGLang-Omni's speech request model, probed as a JSON schema, since its server publishes none (`runtimes.InstallSpeech`) |

The gateway asks a pool's servers when a listing or a request needs the answer, and keeps it a minute (`speechSaid`, `internal/gateway/speech_routes.go`).

## Runtimes

Any model launches on any installed runtime. Whether a server loads it is the server's to say, and triage reads why from its log. The launch form offers the runtimes that serve a kind the model is, whatever its format, the ones that list themselves for it first.

| Runtime | Serves | Install |
|---|---|---|
| `vllm-omni` | Speech and omni checkpoints through vLLM's Omni plugin, NVIDIA | recipe (PyPI), adopt |
| `sglang-omni` | Speech and transcription through SGLang's Omni pipelines, NVIDIA | recipe (PyPI or a ref), adopt |
| `llamacpp` | Speech where the projector writes audio, transcription where it hears. A stored projector that writes audio loads with its model. Any other stays off until named | as before |
| `audiocpp` | The families of audio.cpp, from GGUF and safetensors: speech, transcription and its other tasks, by the task of the launch | release, recipe, adopt |
| `nebu-hear` | Transcription by nebu's own server: a NeMo transducer in ONNX form on ONNX Runtime | release, recipe, adopt |

- **vllm-omni** (`pkg/runtimes/vllm_omni*.go`). `vllm serve <dir> --omni`, the directory named as the repository since the server resolves some pipelines by name. Launch settings are laid over the install's deploy config for the model type. What the launch serves is read from the `Supported tasks` line of its log. A 503 `unhealthy` health answer is final and restarts the instance.
- **sglang-omni** (`pkg/runtimes/sglang_omni*.go`). `sgl-omni serve --model-path <dir>`. The server cannot bind port zero, so a launch reserves a port (`runtimes.PortNamer`).
- **audiocpp** (`pkg/runtimes/audiocpp*.go`). The server starts a model under a family. A launch that names none takes it from the GGUF header where audio.cpp's converter wrote one, else from the install's own catalog (`model_specs/<family>.json` beside the server, which a release ships and the recipe copies): the family whose package holds the file, or the only one published in the repository. Failing that it is the family the install lists under a name the model goes by: its config's `model_type`, its architecture, its repository's name. A model that matches nothing is launched under its `model_type` as audio.cpp spells one, or with no family, and the server answers. The spec the route's traits are read from is the header's, else the catalog's. The server is given the stored file at its place in a layout of the repository, so what the family loads beside it is found. The launch form offers the families and backends the install lists (`runtimes.InstallChoices`, `ParamState.choices`). The launch itself refuses nothing.
- **nebu-hear** (`cmd/nebu-hear`, `pkg/hear`, `pkg/asr`). A server of its own, installed as any runtime's is: opening a shared library takes the host's loader, and nebu is linked without one. A release of nebu carries the server for each platform with ONNX Runtime's library beside it, and the runtime's `release` method downloads both in one archive. The release takes the library from the wheels of ONNX Runtime's package on PyPI, each pinned by its SHA-256 (`scripts/onnxruntime`, `make hear`): 1.32.0, and 1.23.2 for macOS on Intel, the last published for it. None is published for FreeBSD, whose archive carries a note in its place. On Windows the library needs the Visual C++ runtime. No cgo: ONNX Runtime is a shared library opened at run time, and `pkg/ort` calls its C API. A launch opens the library its `library` param names, else the one the install keeps beside its server, where a release ships it and the recipe links the one it fetches from PyPI, else the one the host's packages installed, such as `/usr/lib/libonnxruntime.so`. The engine reads the decoder's state shape from the graph and decodes TDT and RNN-T exports greedily. Recordings longer than 40 seconds are cut at pauses. Non-WAV input goes through the host's `ffmpeg`.


## Gateway: speech

`chat.Speech` has a stage of its own, `exchange.speech` (`internal/gateway/speech.go`), where it used to pass through. A body it cannot parse still passes through as sent.

### What a request may say

OpenAI's fields, and beside them what open models take. Every field beyond OpenAI's is optional.

| Field | |
|---|---|
| `model` | A route. Left out, it is the voice's own model, else the default in Settings, else the first ready route that speaks |
| `input` | Text of any length, since a long text is cut here and not by the runtime |
| `voice` | A nebu voice by name or `{"id": "voice_…"}`, else the runtime's own preset by that name |
| `instructions` | A style or a design, over the voice's own |
| `response_format` | `mp3`, `opus`, `aac`, `flac`, `wav`, `pcm`. Default `mp3` |
| `speed` | A rate, the runtime's to bound |
| `stream`, `stream_format` | `audio` or `sse`, events carrying `pcm`, `wav` or `mp3` |
| `language` | A name or a code, over the voice's own |
| `ref_audio`, `ref_text` | A clip for this request alone, a data URL or a link fetched through the outbound guard |
| `seed`, `extra_params` | Passed to a runtime that takes them |

### Gateway: transcription

`chat.Transcription` has a stage of its own (`internal/gateway/transcription.go`).

- **A request naming no model** goes to the default: the one Settings name, else the first route with a transcription endpoint, else the first audio chat model.
- **An audio chat model** transcribes through the gateway: the recording is cut at pauses into windows of 30 seconds, 10 when times are asked for, and each is sent in a chat as an `input_audio` part. The gateway answers `json`, `text`, `verbose_json`, `srt`, `vtt` and a stream of `transcript.text.delta` events.
- **A server that answers fewer formats** says which (`TranscriptionTraits.Formats`). Asked for another, the gateway asks for one the server answers and makes text from JSON and subtitles from timed segments. A format it can make from none of them goes to the server as it was asked.

## Voices

`voice` is looked up among the caller's voices and the shared ones before the request is decided. A voice found is written into the body in the upstream's own terms and `voice` is taken out:

| The voice is | A runtime taking a clip gets | A runtime taking names alone gets |
|---|---|---|
| Cloned | `ref_audio` as a data URL, `ref_text`, `language` | The same, which is the runtime's to take or refuse |
| Designed | The same, from the clip the design was frozen into, with its `instructions` | The same |
| A preset | `voice: <preset>` | `voice: <preset>` |

The request's own word stands over the voice's wherever it has one: `instructions`, `language`, `speed`, a setting in `extra_params`, even a `ref_audio` of its own, which leaves the voice only its style.

A name nobody holds is what every OpenAI client sends, since OpenAI requires one. Sent to a model that has no voice by that name, it is spoken in the default voice of Settings when one is set, in the voice held for the caller otherwise, and the trace says which name was not held. Sent to a provider, it is the provider's to judge.

What a runtime's endpoint takes is `SpeechTraits`, above. A relay, a pool joined by address and an instance on another member are taken as OpenAI's: any voice name, six formats, streams.

The lookup happens on the node the request entered, where the caller is known, so a forwarded request carries the clip and the member serving it needs no voice of its own.

### A format the server does not encode

A request for `mp3`, `opus`, `aac` or `flac` on a route that encodes none of them is still answered: the gateway asks the route for WAV and the host's `ffmpeg` encodes it, whole. On a host without `ffmpeg` the request goes to the route as it was asked.

### Settings

A route's settings are the ones it lists (`SpeechRoute.params`). A request names them in `extra_params`, a voice keeps a value for each by name, and the Voices page draws them with the form launch settings are drawn with.

- No value is checked. A number outside the range, a word outside the choices and a value of another type are sent, written as the type the route lists where they read as it.
- A setting the route does not list is sent as it is.

### Text in as it is written

`WS /v1/audio/speech/stream` (`internal/gateway/speech_stream.go`) takes text as it is written and answers audio as it is made, in front of every speech route. It is vLLM-Omni's protocol (`session.config`, `input.text`, `input.done`, `session.close` in, `audio.start`, binary frames, `audio.done`, `session.done` out) with `input_format`, `paced` and `split_granularity` beside it. Each sentence is one request to `/v1/audio/speech` through the gateway itself, made a little ahead of playback (`teller.go`).

### Whole or in segments

A runtime says whether its endpoint streams audio as it makes it. OpenAI's and anything that says nothing streams.

| The request asks for | The runtime streams | What happens |
|---|---|---|
| anything | yes | **Whole.** One upstream request, its answer relayed as it comes |
| `pcm` or `wav`, or events | no | **Segmented**, below, however short the text: audio starts with the first sentence |
| any other format | no | **Whole.** One request, the runtime's own file |

Segmented:

1. **Split.** `speech.Split` cuts the text at sentence ends, never inside a number, an abbreviation or a `[sound]`. The first segment is short, a clause of at most 80 columns, so audio starts early. Later ones are whole sentences joined up to 240, about fifteen seconds. It knows CJK and Indic sentence marks and cuts by width where a script has no spaces.
2. **First alone, then two.** The first segment is the request itself, sent down the decision's endpoints and read whole before anything else is asked for. A runtime that batches finishes a batch together, so a first sentence sent with others would wait for them. After it, two segments are made ahead of the one being written, to the endpoint the first went to. A third bought nothing where it was measured.
3. **Write in order.** Each finished segment is written at once: raw for `pcm`, as frames for `mp3` with each file's ID3 tag and length table left out, as `speech.audio.delta` events when asked. The first write stamps the trace's first token time, which is the time to first audio.
4. **A WAV is a file.** Asked for plainly, a `wav` is kept until it is whole and sent with a header that says how long it is, as programs reading one expect. Asked for with `stream` or `stream_format`, it starts at once under a header that says it runs to the end, as OpenAI's does. A file past 16 MiB of samples is written as it comes after all.
5. **Fail in place.** A segment the runtime refuses ends the answer there: as the last event of a stream of events, as a stream that simply ends, the trace saying which segment and why. A refusal of the first segment is the request's own answer, with the runtime's status and words, as is any failure of a WAV kept whole.

A client that goes away cancels what is in flight.

What a request carries reaches the runtime as it was sent, and the runtime is the one that refuses it: a clip of any length and in any container, with its words or without, a format, a speed, an empty text. A link in `ref_audio` is fetched by the gateway through its outbound guard and sent as the recording. Two things are settled here:

- A voice name the route does not list, as above.
- More text in one request than a segment holds, on a route that does not stream.

### Held voices

A model that speaks from a clip speaks as someone else every time it is given none. A client that reads an answer one sentence to a request, as most do, would hear a different person in every sentence.

So the first thing such a model says for a caller becomes that caller's voice (`internal/gateway/hold.go`):

- A request that names no voice, to a runtime that takes a clip, speaks from the clip held for its caller. The key is the caller, the route and the `instructions`, so a design asked for twice is the same voice twice.
- The first such request makes it. Segmented, its first segment's samples and words are the clip, at no cost. Whole, as a file, the opening of its text is spoken once as samples first and the request then speaks from that.
- Requests that arrive while the voice is being made wait for it, so four sentences sent at once come back in one voice and not four.
- A first segment too short to be a voice takes in the sentence after it. A text under 40 columns keeps none and costs nothing.
- A request with a `seed` asks for the same audio every time and is left alone. So is one that sends `X-Nebu-Voice-Hold: no`, as nebu does when a voice is being designed and every take must be new.
- Held in memory, 128 at most, let go after twelve hours unused. A voice meant to last is made and named.

A segmented request, a realtime session and a client's own loop of requests all come to the same place, and none of them holds a voice of its own.

### Events

`sse` answers OpenAI's two events:

```
event: speech.audio.delta
data: {"type":"speech.audio.delta","audio":"<base64 pcm16>","sample_rate":24000,"channels":1,"segment":0,"text":"Hello there."}

event: speech.audio.done
data: {"type":"speech.audio.done","duration":3.2,"segments":4,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}
```

`segment` and `text` are nebu's, there so a client can show the words being said. `sample_rate` and `channels` ride with samples and not with `mp3`. A raw stream of samples says its rate in `X-Audio-Sample-Rate` and `X-Audio-Channels`, which the runtime's own answer does not.

### The trace

`TRACE_KIND_SPEECH`, and `TRACE_KIND_TRANSCRIPTION` for the paths that were `OTHER`. A speech trace's response is a summary: seconds of audio, segments, bytes, format, the voice by name, whether it was the held one, and a name that was not held. Its request keeps the text and never the clip, which is shown as its size.

## Voices

A voice is a record: how to sound, kept once, usable from every surface (`proto/nebu/v1/voice.proto`, `internal/voices`).

- **Cloned.** A recording or an upload. A WAV file is kept as it is: its rate, its channels, its whole length. Anything else is decoded through `ffmpeg` when the host has it, else refused naming what the host reads, and kept as the WAV it decoded to. With no transcript given, the default transcription route writes one where one is ready, and the voice is kept without where none is.
- **Designed.** `instructions` and a sentence go to the speech route once. The clip that comes back is kept as the voice's sample, with the sentence as its transcript. From then on a designed voice is a cloned one with its design beside it, the same on every request, with no seed. A take heard and liked in the page is the one kept.
- **Preset.** A name the runtime knows.

A voice also carries a language, a speed, settings for its model (sent as `extra_params`), whether every account may speak with it, and a note of who consented where one was written.

### Kept

A `voices` table owned as conversations are (provider, subject), the clip in the content store by digest, held from the sweep as chat files are. One migration.

### Reached

- **`VoiceService`** (Connect): `ListVoices`, `GetVoice`, `CreateVoice`, `UpdateVoice`, `DeleteVoice`, `GetVoiceSample`, `PreviewVoice` (a sentence in a voice not yet saved), `TranscribeSample`, `ListSpeechRoutes` (what speaks, what each family takes, what transcribes, and what a request naming none is served by). The inference scope: a voice is a thing of the person speaking, as a conversation is. Sharing one needs operate.
- **The gateway**, for clients that speak OpenAI: `GET /v1/audio/voices`, `POST /v1/audio/voices` (multipart `name`, `audio_sample`, `ref_text`, `consent`, or JSON `{"type":"prompt","name":…,"prompt":…,"model":…}`), `GET` and `DELETE /v1/audio/voices/{id}`, `GET /v1/audio/voices/{id}/sample`. The same store. A gateway key has voices of its own, kept under the key's digest.
- **The mesh.** A voice rides the request, above, so nothing is replicated.

## Realtime

`GET /v1/realtime`, a WebSocket speaking OpenAI's Realtime protocol as it is now (`session.update`, `response.output_audio.delta`, `conversation.item.added`), and reading the names it used before (`modalities`, `voice`, `input_audio_format` at the session's top). A client written for OpenAI's connects by changing the base URL. `internal/gateway/realtime.go`, `realtime_turn.go`.

### Who does what

A session names up to three routes with fields the protocol already has:

| Leg | Named by | Unset |
|---|---|---|
| **Think** | `model`, in the query | Refused before the socket opens |
| **Listen** | `session.audio.input.transcription.model` | The think route itself when it hears audio and no transcription was asked for. Else the default in Settings. Else the first ready route that transcribes |
| **Speak** | `session.audio.output.voice`: a nebu voice names its model. `session.audio.output.model`, nebu's own field, over it | The default in Settings. Else the first ready route that speaks |

`Settings.voice` holds the three defaults: `transcription_model`, `speech_model`, `voice`.

**When the think route is itself a realtime model** (its capabilities hold `realtime`) the socket is joined to the runtime's own `/v1/realtime` and the gateway does none of what follows (`realtime_splice.go`). The cascade is what the gateway does for every route that cannot.

### A turn

```
mic ─► input_audio_buffer.append ─► buffer ─► turn detector ─► speech_started … speech_stopped
                                                                        │ commit
                                                                        ▼
   Listen   pcm ─► wav ─► POST /v1/audio/transcriptions ─► …input_audio_transcription.completed
                                                                        │
                                                                        ▼
   Think    POST /v1/chat/completions, stream
                                                                        │ text, cleaned, cut into segments
                                                                        ▼
   Speak    POST /v1/audio/speech per segment, pcm ─► resample ─► response.output_audio.delta
```

- **Listen.** The utterance is wrapped as WAV and sent whole when the turn ends. Its transcript arrives whole. When the think route hears audio and no transcription model is set, the audio goes to it as an `input_audio` part and the user's item has no transcript.
- **Think.** A chat completion, streamed, with the session's `instructions` as the system text, its items as the messages, its `tools`, `tool_choice`, `max_output_tokens`, `temperature` and reasoning effort. With no instructions set the system text is four sentences saying the answer will be spoken: short, no lists, no markup. A call to one of the client's functions is answered as `response.function_call_arguments.delta` and `.done`, and the turn goes on when the client sends the `function_call_output` and asks for a response. Tools of the route's own profile run in the gateway, as they do for chat.
- **Speak.** The answer's text passes `speech.Cleaner` as it arrives (reasoning, code blocks, tables, markup and links out) and then the same splitter as a segmented speech request. So the first clause is on its way to the speech route while the language model is still writing the second sentence. Each segment is its own speech request: first alone, then two ahead. `response.output_audio_transcript.delta` carries each segment's words when its audio does, so the transcript never runs ahead of the sound by more than a segment.
- **Kept to playback.** Audio is made many times faster than it plays. A segment is sent only when the client's playing of the answer is within six seconds of needing it. An answer talked over has then cost a segment or two and not all of itself, and a client on a slow link is never sent more than it can take.
- **`output_modalities: ["text"]`** skips Speak and answers `response.output_text.delta`.

### Turns

`session.audio.input.turn_detection`:

- **`server_vad`**, the default. `pkg/audio` holds the detector: a band-passed frame energy (300 to 3,400 Hz, where speech is and rumble is not) against a noise floor that follows the room, with the spectral flatness of the frame as a second vote, so a hum or a fan is not speech and a cough does not start a turn. `threshold` moves how far above the floor speech must be. `prefix_padding_ms` and `silence_duration_ms` are OpenAI's and default to theirs, 300 and 500. `idle_timeout_ms` is honored.
- **`semantic_vad`** is accepted and served by `server_vad` with its silence from the eagerness (low 1,200 ms, medium 700, high 400). The session it answers with says `server_vad`, so a client sees what it got.
- **`null`.** The client commits. Push to talk.

The detector is an interface of two methods. A learned one can take its place without the session knowing.

A turn that ends is owed an answer, given once nothing stands in the way: nobody is speaking, no answer is being made, and everything said has been written out.

- A turn in which nothing was said (a noise, a cough, a silence committed) leaves the conversation and owes nothing.
- With `interrupt_response` off, someone who speaks while an answer is being made is answered when it ends. The first answer is read by the model after the question it answered, though the second question came before it was said.
- A noise that cuts an answer off before a word of it was said leaves the question owed, and it is asked again.

### Interrupting

Speech starting while an answer is being made or played, with `interrupt_response` on:

1. The think request and every speak request in flight are cancelled through their contexts, which closes their upstream connections.
2. `response.done` says `cancelled`, `turn_detected`.
3. The client stops its playback and sends `conversation.item.truncate` with the milliseconds it played. The session keeps, for each segment, its text and its length in samples, so it cuts the assistant's item to the segments heard and the share of the last one, at a word (`speech.Heard`). The next prompt holds what the person heard and nothing they did not.

A client that never sends the truncate leaves the item as the text whose audio was sent, which is the most it could have played, and with audio kept to playback that is close.

### Formats

- In and out: `audio/pcm` at 24 kHz, `audio/pcmu` and `audio/pcma` at 8 kHz. 16 bit, mono, little endian, base64.
- `pkg/audio` resamples with a windowed sinc filter, since a speech model's rate is its own. It also reads and writes WAV and G.711.

### Events

Client: `session.update`, `input_audio_buffer.append`, `.commit`, `.clear`, `conversation.item.create`, `.retrieve`, `.truncate`, `.delete`, `response.create`, `response.cancel`.

Server: `session.created`, `session.updated`, `conversation.item.added`, `.done`, `.retrieved`, `.truncated`, `.deleted`, `conversation.item.input_audio_transcription.completed`, `.failed`, `input_audio_buffer.speech_started`, `.speech_stopped`, `.committed`, `.cleared`, `.timeout_triggered`, `response.created`, `.done`, `response.output_item.added`, `.done`, `response.content_part.added`, `.done`, `response.output_text.delta`, `.done`, `response.output_audio.delta`, `.done`, `response.output_audio_transcript.delta`, `.done`, `response.function_call_arguments.delta`, `.done`, `error`.

A `?intent=transcription` session is Listen alone: live dictation.

Anything else (`mcp` tools, `prompt`, images, out of band responses with `conversation: "none"`, items added anywhere but at the end) answers an `error` event naming the field and leaves the session open, as the protocol says most errors do. A refused `session.update` changes nothing.

### Who is calling

- A bearer token or the session cookie on the upgrade, as every gateway path. From a browser that cannot set headers, the subprotocols `realtime` and `openai-insecure-api-key.<token>`, as OpenAI's own client sends. A page of another origin may open a socket only with a key it holds, never on the browser's cookies.
- A browser is told nothing of why a socket failed to open. So the path, asked for plainly, answers 426 only when nothing else is wrong with the request, and the reason when something is.
- The legs go through `Gateway.ClientAs`, an in process client that carries the session's identity, so each leg is traced to the caller, counted against their budget, signed with their provider credential, and spoken in their voices.
- Each leg's request id is the session's with the turn and the leg (`sess_….3.speak.1`), so Traffic finds a whole conversation by one search. The session is one trace of `TRACE_KIND_REALTIME`: its length, its turns, its seconds heard and spoken, and why it ended.

### Limits

Nothing bounds a conversation until the configuration sets a bound.

| | Default | Where |
|---|---|---|
| A session's length | none | `gateway.realtime.max_session` |
| Sessions at once | none | `gateway.realtime.max_sessions` |
| Audio buffered and uncommitted | none | `gateway.realtime.max_buffer` |
| One client event | none | |
| Idle with no audio and no event | none | `gateway.realtime.idle` |

A route's own policy (in flight, rate, timeouts) binds each leg as it binds any request.

## When things go wrong

| What | What the caller sees | What nebu does |
|---|---|---|
| No route speaks | A request naming no model is refused as one naming an unknown model is. A session's answer ends `failed`, saying to launch a speech model or ask for text | |
| The voice is unknown and the runtime has no voice by that name | The default voice, or the one held for the caller | The trace names the name that was not held |
| The voice's clip is gone from the store | 409 naming the voice | The voice says why it cannot speak, in its list |
| A clone sent to a runtime that takes names alone | 400 saying so | |
| A segment fails mid stream | The audio so far, then the failure as the stream's last event | The trace says which segment and why |
| A segment of a WAV file fails | 502 naming the segment | No half file is sent |
| The text is one sentence of 5,000 characters | Cut by width at a space, never mid word | |
| The runtime's rate is not the session's | Nothing | Resampled |
| Listen fails in a session | `…input_audio_transcription.failed`, the turn is dropped, the session lives | |
| Listen hears nothing | The turn is dropped quietly | No think request is made on silence |
| Think fails | `response.done` with `failed` and the reason | The session lives, the user's item stands |
| Think or Speak breaks off part way | `response.done` with `incomplete`, the words said so far as the transcript | The item keeps the words that were spoken |
| The person talks over the answer | It stops within one frame of the detector, 20 ms, plus what the client had buffered | Above |
| Noise sets off the detector | A turn nothing was said in is dropped. An answer it cut off before a word is made again, one it cut off part way is not | Raise `threshold`, or use `null` |
| The client reads too slowly | The session ends | Its trace says so |
| The client vanishes | | Every leg is cancelled, the session's trace says so |
| The daemon stops | An `error` event, then close code 1012 | Sessions are not kept: a conversation is the client's to save |
| The speech runtime is on another member | Nothing | Each leg is forwarded as any request is |
| The speech runtime stops serving for good | The leg's failure, for about half a minute | The instance is restarted, as Staying up says |

## Web

### Voices

A page at `/voices`, in the rail, open to every role that chats (`web/nebu/src/lib/pages/voices`).

- A list: name, what it is, kind, model, language, the clip's length. "Hear it" speaks a sentence in the voice. The menu edits it, plays its clip, deletes it.
- **New voice**, three ways, each heard before it is kept.
  - *From a recording.* Record or choose a file. A WAV file goes to the daemon as it is and anything else is decoded by the browser first. The daemon says how long it is and writes out what it says.
  - *From a description.* Free text, a sentence, Generate, and Another take until one is liked. The take heard is the clip kept.
  - *One of a model's own.* The names the route lists.
- Settings has a Speech card: the default routes and the default voice, which must be one shared with every account.

### Chat

- **Read aloud** asks for `pcm` and plays it as it arrives through one `AudioContext` (`src/lib/audio/pcm.ts`), so a long answer starts speaking after its first sentence where it used to wait for the whole clip. The voice is picked from the voices kept and the model's own. It is always picked and never typed: the voices kept, then the model's own, each with what the model says of it. The browser's voice stays as the fallback it is.
- **Read as it is written.** With the switch on, an answer's text goes into one speech socket as it arrives and is spoken a sentence at a time, each once and back to back. Before, the finished answer was read again from the top a second into the first reading. Stopping it leaves the rest of that answer unread.
- **Talk.** A button beside the microphone opens a call over `/v1/realtime` (`talk.svelte.ts`):
  - The microphone through an `AudioWorklet` at 24 kHz with the browser's echo cancelling on, so the model does not hear itself.
  - A ring that swells with whoever is speaking, a mute, a hang up.
  - Talking over an answer stops it, and the thread keeps what was heard of it.
  - What is said, both ways, joins the thread as ordinary turns as it happens, so the conversation is the one `ChatSession` saves, and typing carries on from it. What is typed during a call is said into it.
  - A call carries on from the turns before it.
- **Volume.** One setting in the chat's settings, kept by the browser, turns down everything the page speaks: answers read aloud, calls, and voices being heard. A speech model's output is passed on at the level it was made at, and OmniVoice's peaks at full scale.
- Speech routes stay out of the chat model picker.

### Serve and Models

- **Launch offers every runtime the host has installed**, the ones that say they serve the model first. A model goes on any of them: whether a server loads it is the server's to say, and its log, read by triage, says why when it does not. A relay is offered only for the provider reference it reaches.
- A route that transcribes has a box to send it a recording, beside the one that speaks a sentence.

- The Kind column, facet and badges take Speech. Launch and the slot editor draw the `vllm-omni` form from its params as they draw every runtime's, and Launch lists a speech checkpoint's missing parts with their pull buttons, as it does a diffusion model's.
- A speech model's instance panel has a box to type a sentence and hear it, with the time to first audio.

## MCP and CLI

| Tool | Behind it | |
|---|---|---|
| `speak` | `/v1/audio/speech`. Answers the clip as audio content | |
| `transcribe` | `/v1/audio/transcriptions`, from base64, a link, or a kept voice's clip | read-only |
| `list_speech_routes`, `list_voices`, `get_voice` | `VoiceService` | read-only |
| `create_voice`, `update_voice` | `VoiceService`, the clip as base64 or a link | |
| `delete_voice` | `VoiceService` | destructive |

No tool of nebu's MCP server reads or writes a file of its host, and these do not start. A recording reaches them as base64 or as a link the gateway fetches through its outbound guard. They act as the account that calls them, so they speak in its voices.

| Command | |
|---|---|
| `nebu speak "text" [--voice V] [-o FILE]` | To the speakers as it arrives, through `paplay`, `aplay`, `pw-play`, `play` or `ffplay`, whichever the host has. With `-o`, into a file, its format from the name |
| `nebu transcribe FILE` | |
| `nebu voices list, show, add, design, preset, update, remove, routes` | `design --try` plays each take and asks before keeping one |
| `nebu talk MODEL` | A spoken conversation from the terminal: `parecord`, `arecord`, `pw-record` or `rec` in, a player out. Without `--headphones` the microphone is shut while the model speaks, since a terminal has no echo cancelling. A line typed is said into the call, and with no recorder on the host typing is all of it |

The MCP instructions have a section: what a speech model is, that a voice is made once and named after, and that a spoken conversation needs three routes ready.

## Not in it

- **WebRTC and SIP.** The WebSocket alone.
- **Discord voice channels.** They need an Opus encoder, and the binary is built without cgo.
- **Encoding compressed audio as it is made.** A whole request gets the runtime's own `mp3` or `opus`, or one `ffmpeg` makes of the route's WAV once it is whole. What the gateway joins as it streams is samples and `mp3` frames.
- **Transcripts as they are heard.** A turn's words arrive when the turn ends.
- **A conversation's tool servers in a call.** A route's own tools run. The ones a chat picks for itself ride request headers a browser's socket cannot send.
- **Music and sound effects.** The kind and the route would take them. Nothing here shapes their requests.
- **Voice conversion, diarization, word timestamps.**
- **A learned turn detector.** The interface is there for one.

## Checked

By tests, in the tree:

- `pkg/audio`: WAV round trips in every sample format, G.711, the resampler, the turn detector on voiced sound over hum, hiss and clicks, MP3 frames against a real encoder's file.
- `pkg/speech`: the splitter over numbers, abbreviations, quotes, CJK, one enormous sentence, text arriving a token at a time. `Speakable` and the streaming `Cleaner`.
- The runtimes: the prepared directory's links, the final health answer, triage.
- The gateway against a fake runtime that answers whole clips: segments in order in every format, a WAV whole and streamed, events, a request the runtime refuses, voices of all three kinds against both kinds of runtime, the held voice across requests and callers and four requests at once, the default voice, a server joined by address.
- Realtime against fake listen, think and speak routes: a turn end to end, talking over an answer with a truncate, turns owed an answer, a noise that cuts an answer off, audio kept to playback, a function call, a transcription session, each failure, the limits, keys from a browser, a runtime handed the socket.
- MCP tools and CLI commands against fakes, the call from a terminal with stand-in recorder and player.
- `go test ./...`, the race detector on the packages touched, `go vet`, `staticcheck`, `buf lint`, `npm run check`. The race detector found one fault of the design: an answer of four segments or more could stop for good in a call, its later segments having taken the places its second needed. Segments now take their places in order.

By running it, on this host, an RTX 3080 Ti:

- The recipe built. `k2-fsa/OmniVoice` pulled with its tokenizer, launched in 28 seconds, and spoke through the gateway. Whisper wrote back what was asked, word for word.
- 845 characters asked for as `pcm`: first audio at 0.43 seconds, 48.8 seconds of speech in 2.2.
- A long text asked for as `mp3`: 31.9 seconds of audio from four segments in 5.0 seconds.
- Four requests naming no voice, as `pcm`, `wav` and `mp3`: the first made the caller's voice and the rest spoke from it.
- A voice designed from the family's words in the web page, heard and kept. A voice cloned from that clip. Speech in each.
- A call from the terminal, with a recorded microphone: heard, answered, and spoken by OmniVoice in a kept voice.
- A call in a headless browser with a recorded microphone, against the stub: both turns joined the thread and the conversation was saved.
- The breaker tripped on purpose, and the instance came back by itself.

On 2026-12-03, through a scratch daemon on this host:

- Recipes built: `audiocpp` (CUDA), `sglang-omni` (PyPI 0.2.0), `vllm-omni` (0.34.0), `onnxruntime`.
- `audiocpp`: Kokoro spoke through the gateway with its voices, languages and settings read from its header, and Moonshine transcribed it word for word. The launch form listed the install's 161 families.
- `audiocpp` 0.9.7 with `Zyphra/ZONOS3-Mini`: `backbone-ptq` listed two parts, `zac-keep2` and `spk-encoder`, and pulled with them. It launched with `--family zonos3` taken from the install's catalog, on Vulkan, and spoke through the gateway: with a voice name it does not list, with a clip in `ref_audio`, and in a voice kept from a 9.7 second 44.1 kHz recording, which was kept at that length and rate.
- `audiocpp` built from `main` by the recipe, the catalog copied beside the server: `Ekam/Libra-TTS` `model` listed `codec` as its required part from the family's spec, launched from `model.safetensors` with `--family libra_tts` taken from the model's own name, and spoke through the gateway as `wav` and `mp3`, its eight voices and sixteen languages listed from the spec. Release 0.9.7 has no such family and says so itself.
- The launch form in headless Chromium: a family and a task the install does not list, typed into their fields, were taken and rendered into the command.
- `nebu-hear`: `istupakov/parakeet-tdt-0.6b-v3-onnx` `int8` transcribed WAV and WebM as `json`, `verbose_json`, `text` and `srt`.
- `vllm-omni`: `k2-fsa/OmniVoice` at `float16` spoke. Its settings came from the server's schema and the install's deploy config, and a request's `extra_params` reached it as members.
- `llamacpp`: `ggml-org/Qwen3-TTS-12Hz-1.7B-Base-GGUF` spoke with nothing but the model named, its projector loaded and planned.
- `sglang-omni`: `openai/whisper-tiny` launched on the GPU and transcribed, `srt` included. The install's speech request schema was probed.
- The catalog against the live hub: a page for each of `audiocpp` and `nebu-hear`.
- The web app in headless Chromium: the launch form, the instance panel, the voice editor and Settings, with no console errors.

Not run:

- Speech on `sglang-omni`. No model it speaks fits beside what this card already holds.
- A language model and a transcription model beside OmniVoice in one call. The card had room for one model, so the stub stood in for the other two legs.
- Talking over an answer with a real microphone and real speakers, in the browser or the terminal. The path is tested against fakes.
- A speech model on another member of a mesh.
- Whether a held voice sounds like the same person to an ear. It is the model's own cloning from its own clip, and no one listened to compare.
