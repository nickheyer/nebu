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

`MODEL_KIND_SPEECH`: a model that answers in audio. Synthesis models, and omni models that talk. A model that only listens (Whisper, Parakeet) stays a language model, served as it is today.

- **In search**, a hit is speech by its task (`text-to-speech`, `text-to-audio`, `audio-to-audio`), by its library (`omnivoice`, `qwen-tts`, `cosyvoice`, `chatterbox`, `f5-tts`, `fish-speech`, `kokoro`, `coqui`, `espnet` with a speech tag), or as an `any-to-any` model tagged with what it answers in. `sources.Kind`.
- **In a descriptor**, a safetensors checkpoint is speech when its config says so, read where the format reads its headers (`pkg/speech/detect.go`):
  - its `model_type` or first architecture is a family the table below knows, or
  - it holds a key no text model has: `num_audio_codebook`, `audio_vocab_size`, `talker_config`, `code2wav_config`, `vocoder_config` and their like.

  A config whose type or class says speech to text, CTC or Whisper is never speech, whatever keys it holds: a model that only listens carries a codec too. The real configs of Qwen2-Audio, Gemma 3n, Voxtral, Whisper and Kyutai's speech to text are fixtures that must stay language.

  The descriptor keeps the family, the rate, the voices the config lists and the parts the checkpoint loads in its metadata. `descriptor.Revision` is 4, so stored descriptors are rebuilt.
- The kind facet, the Kind column and `--kind speech` take the new name. Nothing else in the catalog changes.

### Families

A table in `pkg/speech/families.go`, read by the runtime, the gateway and the Voices page. It refines. A family it does not know still runs, as the last row.

| Family | Clones | Designs | Presets | Streams itself | Most text at once |
|---|---|---|---|---|---|
| `omnivoice` | from a clip and its transcript | attributes, English and Chinese | none | no | 500 |
| `qwen3_tts_base`, `_voice_design`, `_custom_voice` | Base | VoiceDesign | CustomVoice | yes | its own |
| `cosyvoice3`, `chatterbox`, `higgs_audio`, `voxcpm2`, `index_tts` | from a clip | no | some | not measured | not measured |
| anything else | tried, the runtime's refusal shown | passed as `instructions` | passed by name | no | not bounded |

- For `omnivoice` the table also holds what a design may say (gender, age, pitch, whisper, ten English accents, twelve Chinese dialects), the thirteen sounds a text may hold (`[laughter]`, `[sigh]` and the rest), and that a clip is best at 3 to 10 seconds.
- A Qwen3-TTS checkpoint does one task of its family, which its config names and its server demands in every request. So each is a family of its own, and its `task_type` rides every request.
- A server nebu did not launch is known by its model's name alone. `speech.Named` finds the family a name holds, so a vLLM-Omni joined by address as `--runtime vllm-omni --model OmniVoice` is cut and cloned for as one nebu launched.
- Only OmniVoice was run. The other rows were read from their published configs and from vLLM-Omni's source.

### Parts

A speech checkpoint loads more than one set of weights. OmniVoice's repository holds `model.safetensors` and `audio_tokenizer/model.safetensors`, and the safetensors format makes those two groups, because a group is a directory.

One rule, no table: **a weight group in a subdirectory of a speech checkpoint is a part of it.**

- A part is stored as a group of its own, a component that remembers the checkpoint that loads it.
- `Inspect` lists the parts. `Pull` brings them with the checkpoint unless `alone`.
- A repository named with no group means its checkpoint: `nebu pull k2-fsa/OmniVoice`, `nebu run k2-fsa/OmniVoice`.
- A launch links the checkpoint's files and each part under its own subdirectory into the prepared directory, and serves that. The loader finds `audio_tokenizer/` where the repository had it and reaches for nothing on the network.
- A launch missing a part is refused before any process starts, naming the pull that brings it. Without the refusal the server dies twenty seconds in on a path it takes for a repository id.
- The plan counts their bytes with the checkpoint's.

The rule misses a loader that reads loose files beside the checkpoint, as VoxCPM2 reads `audiovae.pth` from the root. `nebu pull --file` joins such a file to the group by hand.

## Runtime: vllm-omni

A runtime of its own beside `vllm`, because what it serves is another kind, its form is another form, and its memory is planned another way (`pkg/runtimes/vllm_omni*.go`).

| | |
|---|---|
| ID, name | `vllm-omni`, vLLM-Omni |
| Kind, formats, API | Speech, `safetensors`, OpenAI |
| Requires | An NVIDIA GPU |
| Installed by | The `vllm-omni` recipe, or adopting one already on the host |
| Health | `/health`. An answer of 503 `unhealthy` is final, below |
| Capabilities | `speech` |

### The recipe

`vllm-omni` (`pkg/recipes/vllm_omni.go`). vLLM-Omni 0.32 wants Python 3.11 to 3.13 and this host has 3.14, so the recipe does not use the host's Python for the environment:

1. `python3 -m venv`, then `pip install uv` into it. Any Python 3 does.
2. `uv venv --python 3.12`, with `UV_PYTHON_INSTALL_DIR` inside the install. uv uses a matching Python on the host or downloads one, so removing the install removes it.
3. `uv pip install vllm==V vllm-omni==V --torch-backend=auto`. One version for both, since they must match.

vllm-omni names no vllm among its requirements, so installing the plugin alone brings no vllm and no `venv/bin/vllm`. With no version set, the recipe therefore runs step 3 in two: `uv pip install --no-deps vllm-omni` settles the latest version this Python takes, and the environment's Python reads that version and runs step 3 with it. Unpinned on 0.34.0 it resolved 263 packages, where the plugin alone resolved 153.

Variables: `version`, `python`, `extras`, `backend`. It ran in 73 seconds cold and 29 warm, to 9.1 GB. The install is probed for its version and for the 77 model types it registers.

### The launch

`vllm serve <prepared dir> --omni --host H --port P --served-model-name NAME --deploy-config <generated> --step-execution`, offline (`HF_HUB_OFFLINE`, `TRANSFORMERS_OFFLINE`), its own voice store pointed inside the prepared directory.

| Param | |
|---|---|
| `max_num_seqs` | Requests one step batches. 4 for OmniVoice, since batching bought nothing on this card and each slot costs idle memory |
| `num_inference_steps` | The family's own, 32 for OmniVoice. 16 halves the time |
| `dtype` | The checkpoint's. `float16` is 1.4 GB smaller and more than twice as fast, and Whisper heard no difference |
| `step_execution` | On. A request whose caller left stops between steps, where without it the GPU works to the end of what nobody is waiting for |
| `gpu_memory_utilization`, `deploy_config`, `stage_overrides`, `stage_init_timeout`, `trust_remote_code` | Advanced |

The step count and the slots are set through a deploy config nebu writes into the prepared directory, extending the one vLLM-Omni packages for the family. `--default-sampling-params` does not reach the speech path, and per step execution fails every request without a step count.

### The plan

- Every tensor group on the device, the parts' with the checkpoint's.
- No cache term. 1.36 GiB for the framework, 130 MiB a slot, and what a request takes at the family's bound for each slot.
- What requests take is kept apart from what a launch holds at readiness (`MemoryPlan.serving_bytes`, stored with the plan), so that calibration, which learns from readiness, does not learn the headroom away. The first launch taught it a gigabyte of error before this.
- At the defaults: 6.0 GB planned, 5.1 GB held idle, 6.06 GB with four 500 character requests running. At `float16`, two slots, sixteen steps: 3.9 GB planned, 3.5 GB held.

### Staying up

Two failed executions in a row and vLLM-Omni answers its health as unhealthy for good, while its process lives on.

- A runtime may say a health answer is final (`runtimes.HealthFinal`). An instance out of traffic whose runtime says so is stopped and launched again, through the path a crash takes.
- Measured: two failing requests sent straight at the server, the instance restarted four seconds later, ready again 36 seconds after the trip. The kept log ends with the reason, and triage names the breaker and the request that tripped it.
- The gateway keeps the two shapes a client could trip it with from reaching it: a text past the bound, and a step count below one.
- A launch that speaks and answers no chat reads no chat template. OmniVoice ships Qwen's, and was listed as a model that thinks and calls tools.

### Load and capacity

`Capacity` is `max_num_seqs`. Metrics are `vllm_omni:num_requests_running` and `vllm_omni:num_requests_waiting`.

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
| `speed` | 0.25 to 4 |
| `stream`, `stream_format` | `audio` or `sse`, events carrying `pcm`, `wav` or `mp3` |
| `language` | A name or a code, over the voice's own |
| `ref_audio`, `ref_text` | A clip for this request alone, a data URL or a link fetched through the outbound guard |
| `seed`, `extra_params` | Passed to a runtime that takes them |

### Voices

`voice` is looked up among the caller's voices and the shared ones before the request is decided. A voice found is written into the body in the upstream's own terms and `voice` is taken out:

| The voice is | A runtime taking a clip gets | A runtime taking names alone gets |
|---|---|---|
| Cloned | `ref_audio` as a data URL, `ref_text`, `language` | Refused: "model tts-1 speaks in its own voices by name and takes no recording to speak from" |
| Designed | The same, from the clip the design was frozen into, with its `instructions` | Refused the same way |
| A preset | `voice: <preset>` | `voice: <preset>` |

The request's own word stands over the voice's wherever it has one: `instructions`, `language`, `speed`, a setting in `extra_params`, even a `ref_audio` of its own, which leaves the voice only its style.

A name nobody holds is what every OpenAI client sends, since OpenAI requires one. Sent to a model that has no voice by that name, it is spoken in the default voice of Settings when one is set, in the voice held for the caller otherwise, and the trace says which name was not held. Sent to a provider, it is the provider's to judge.

What a runtime takes is `SpeechTraits` (`pkg/runtimes/speech.go`), said by the runtime beside its audio capabilities:

| Trait | Says |
|---|---|
| `Reference`, `Transcript` | It speaks from a clip, and whether the clip needs its words |
| `Instructions`, `Language`, `Seeds`, `Extras` | Which of the fields beyond OpenAI's it reads. The rest are taken out |
| `Streams` | It answers `pcm` and `wav` as it makes them |
| `MaxInput` | The most characters one request may hold, zero for a runtime that cuts a long text itself |
| `AnyVoice`, `Presets` | Whether a name it does not list is still its own to judge, and the names it speaks in |
| `Formats`, `Rate` | What it encodes, and the rate of its bare samples |
| `Always` | Members every request to it carries, such as the `task_type` of a checkpoint that does one task of its family |
| `Least` | The least each setting in `extra_params` may be, for a runtime that fails on a smaller one where it should refuse it |

`vllm-omni` says them by family. A relay, an attached pool and an instance on another member say OpenAI's: names alone and any name, six formats, streams, cuts its own text.

The lookup happens on the node the request entered, where the caller is known, so a forwarded request carries the clip and the member serving it needs no voice of its own.

### Whole or in segments

A runtime says two things of itself that decide this: whether it streams audio as it makes it, and the most characters it takes in one request. OpenAI's and anything that says nothing: streams, no bound. OmniVoice on vLLM-Omni: does not stream, and is bounded at 500.

| The request asks for | The runtime streams | What happens |
|---|---|---|
| anything | yes | **Whole.** One upstream request, its answer relayed as it comes |
| `pcm` or `wav`, or events | no | **Segmented**, below, however short the text: audio starts with the first sentence |
| `mp3`, a text the runtime takes at once | no | **Whole.** One request, the runtime's own file |
| `mp3`, a longer text | no | **Segmented**, each segment asked for as `mp3` and their frames written one after another |
| `opus`, `flac`, `aac`, a longer text | no | Refused, saying which formats are spoken a segment at a time. Their pieces do not play as one |

So the default request of every OpenAI client, `mp3` with no thought for length, works on a model that would run out of memory on it.

Segmented:

1. **Split.** `speech.Split` cuts the text at sentence ends, never inside a number, an abbreviation or a `[sound]`. The first segment is short, a clause of at most 80 columns, so audio starts early. Later ones are whole sentences joined up to 240, about fifteen seconds, or up to the runtime's bound when that is less. It knows CJK and Indic sentence marks and cuts by width where a script has no spaces.
2. **First alone, then two.** The first segment is the request itself, sent down the decision's endpoints and read whole before anything else is asked for. A runtime that batches finishes a batch together, so a first sentence sent with others would wait for them. After it, two segments are made ahead of the one being written, to the endpoint the first went to. A third bought nothing where it was measured.
3. **Write in order.** Each finished segment is written at once: raw for `pcm`, as frames for `mp3` with each file's ID3 tag and length table left out, as `speech.audio.delta` events when asked. The first write stamps the trace's first token time, which is the time to first audio.
4. **A WAV is a file.** Asked for plainly, a `wav` is kept until it is whole and sent with a header that says how long it is, as programs reading one expect. Asked for with `stream` or `stream_format`, it starts at once under a header that says it runs to the end, as OpenAI's does. A file past 16 MiB of samples is written as it comes after all.
5. **Fail in place.** A segment the runtime refuses ends the answer there: as the last event of a stream of events, as a stream that simply ends, the trace saying which segment and why. A refusal of the first segment is the request's own answer, with the runtime's status and words, as is any failure of a WAV kept whole.

A client that goes away cancels what is in flight.

What never reaches a runtime, because of what one does with it:

- A clip longer than twenty seconds or shorter than two. A request's own `ref_audio` is decoded, brought to one channel at 24 kHz, trimmed of its quiet ends and cut to length exactly as a kept voice's clip was, and a link is fetched by the gateway through its outbound guard.
- A clip without its words, to a runtime that needs them.
- A voice name the runtime does not speak in.
- More text in one request than the runtime's bound.
- A setting in `extra_params` below the least the runtime says it takes. OmniVoice fails on zero steps, and two failures end it.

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

- **Cloned.** A recording or an upload. The daemon decodes it (WAV in Go, anything else through `ffmpeg` when the host has it, else refused naming what it reads), mixes to mono, trims the quiet from both ends, refuses under 2 seconds, cuts past 20 with a fade, and keeps it as 24 kHz 16 bit WAV. With no transcript given, the default transcription route writes one, shown to be corrected: a wrong transcript is the usual cause of a bad clone.
- **Designed.** `instructions` and a sentence go to the speech route once. The clip that comes back is kept as the voice's sample, with the sentence as its transcript. From then on a designed voice is a cloned one with its design beside it, the same on every request, with no seed. A take heard and liked in the page is the one kept.
- **Preset.** A name the runtime knows.

A voice also carries a language, a speed, settings for its model (sent as `extra_params`), whether every account may speak with it, and for a shared clone who consented.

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
| A setting the runtime fails on | 400 naming the setting and its least | It never reaches the runtime |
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
  - *From a recording.* Record or choose a file. The browser decodes it to 24 kHz, the daemon says what it will keep of it and writes out what it says, to be corrected.
  - *From a description.* The family's own vocabulary as selects when it has one (OmniVoice: gender, age, pitch, style, accent, dialect), free text otherwise, a sentence, Generate, and Another take until one is liked. The take heard is the clip kept.
  - *One of a model's own.* The names the route lists.
- Settings has a Speech card: the default routes and the default voice, which must be one shared with every account.

### Chat

- **Read aloud** asks for `pcm` and plays it as it arrives through one `AudioContext` (`src/lib/audio/pcm.ts`), so a long answer starts speaking after its first sentence where it used to wait for the whole clip. The voice is picked from the voices kept and the model's own. A provider's route still takes a name typed in. The browser's voice stays as the fallback it is.
- **Read as it is written.** With the switch on, each sentence of an answer is spoken as soon as the next one has begun. Stopping it leaves the rest of that answer unread.
- **Talk.** A button beside the microphone opens a call over `/v1/realtime` (`talk.svelte.ts`):
  - The microphone through an `AudioWorklet` at 24 kHz with the browser's echo cancelling on, so the model does not hear itself.
  - A ring that swells with whoever is speaking, a mute, a hang up.
  - Talking over an answer stops it, and the thread keeps what was heard of it.
  - What is said, both ways, joins the thread as ordinary turns as it happens, so the conversation is the one `ChatSession` saves, and typing carries on from it. What is typed during a call is said into it.
  - A call carries on from the turns before it.
- **Volume.** One setting in the chat's settings, kept by the browser, turns down everything the page speaks: answers read aloud, calls, and voices being heard. A speech model's output is passed on at the level it was made at, and OmniVoice's peaks at full scale.
- Speech routes stay out of the chat model picker.

### Serve and Models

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
- **Encoding compressed audio in the gateway.** A whole request gets the runtime's own `mp3` or `opus`. What the gateway joins is samples and `mp3` frames.
- **Transcripts as they are heard.** A turn's words arrive when the turn ends.
- **A conversation's tool servers in a call.** A route's own tools run. The ones a chat picks for itself ride request headers a browser's socket cannot send.
- **Music and sound effects.** The kind and the route would take them. Nothing here shapes their requests.
- **A second managed engine.** The seam is `SpeechServer` and `SpeechTraits`. An engine for hosts without an NVIDIA GPU is the next one through it.
- **Voice conversion, diarization, word timestamps.**
- **A learned turn detector.** The interface is there for one.

## Checked

By tests, in the tree:

- `pkg/audio`: WAV round trips in every sample format, G.711, the resampler, the turn detector on voiced sound over hum, hiss and clicks, MP3 frames against a real encoder's file.
- `pkg/speech`: the splitter over numbers, abbreviations, quotes, CJK, one enormous sentence, text arriving a token at a time. `Speakable` and the streaming `Cleaner`. Detection against the real published configs of fourteen models. Families by name.
- The runtime: the command and deploy config of a launch, the prepared directory's links, the plan's bytes, the traits of each family, the final health answer, triage.
- The gateway against a fake runtime that answers whole clips: segments in order in every format, a WAV whole and streamed, events, each refusal, voices of all three kinds against both kinds of runtime, the held voice across requests and callers and four requests at once, the default voice, a server joined by address.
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

Not run:

- Any speech family but OmniVoice.
- A language model and a transcription model beside OmniVoice in one call. The card had room for one model, so the stub stood in for the other two legs.
- Talking over an answer with a real microphone and real speakers, in the browser or the terminal. The path is tested against fakes.
- A speech model on another member of a mesh.
- Whether a held voice sounds like the same person to an ear. It is the model's own cloning from its own clip, and no one listened to compare.
