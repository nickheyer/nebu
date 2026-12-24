package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const minBlobStringLen = 256

// JSON field names that commonly carry raw base64 media payloads (outside data: URLs).
var rawBlobFields = map[string]string{
	"b64_json":      "base64",
	"ref_audio":     "audio",
	"init_image":    "image",
	"mask_image":    "image",
	"mask":          "image",
	"control_image": "image",
	"end_image":     "image",
}

// JSON array field names whose string elements may carry raw base64 media payloads.
var rawBlobArrayFields = map[string]string{
	"ref_images":     "image",
	"control_frames": "image",
}

// stripTraceBlobs replaces inline base64 data URLs and large base64 media fields inside JSON
// request or response payloads with compact "(media, N bytes)" placeholders so vision, audio,
// and media traffic never bloats trace storage. Non-JSON and small payloads return untouched.
func stripTraceBlobs(body []byte) []byte {
	if len(body) < minBlobStringLen || !mayContainTraceBlob(body) {
		return body
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	scrubbed, changed := scrubTraceValue(doc)
	if !changed {
		return body
	}
	out, err := json.Marshal(scrubbed)
	if err != nil {
		return body
	}
	return out
}

func stripTraceBlobsString(s string) string {
	if len(s) < minBlobStringLen {
		return s
	}
	b := []byte(s)
	out := stripTraceBlobs(b)
	if len(out) == len(b) && &out[0] == &b[0] {
		return s
	}
	return string(out)
}

func mayContainTraceBlob(body []byte) bool {
	if bytes.Contains(body, []byte(";base64,")) ||
		bytes.Contains(body, []byte(`"b64_json"`)) ||
		bytes.Contains(body, []byte(`"base64"`)) ||
		bytes.Contains(body, []byte(`"input_audio"`)) {
		return true
	}
	for k := range rawBlobFields {
		if bytes.Contains(body, []byte(`"`+k+`"`)) {
			return true
		}
	}
	for k := range rawBlobArrayFields {
		if bytes.Contains(body, []byte(`"`+k+`"`)) {
			return true
		}
	}
	return false
}

func scrubTraceValue(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if rep, ok := scrubDataURL(x); ok {
			return rep, true
		}
		return x, false
	case []any:
		changed := false
		for i, elem := range x {
			nv, c := scrubTraceValue(elem)
			if c {
				x[i] = nv
				changed = true
			}
		}
		return x, changed
	case map[string]any:
		changed := false
		// Anthropic / generic {"type":"base64","media_type":"image/png","data":"..."}
		if typ, _ := x["type"].(string); typ == "base64" {
			if data, ok := x["data"].(string); ok && len(data) >= minBlobStringLen {
				media, _ := x["media_type"].(string)
				if media == "" {
					media = "base64"
				}
				x["data"] = fmt.Sprintf("(%s, %d bytes)", media, decodedBase64Len(data))
				changed = true
			}
		}
		// OpenAI input_audio {"data":"...","format":"mp3"}
		if audioMap, ok := x["input_audio"].(map[string]any); ok {
			if data, ok := audioMap["data"].(string); ok && len(data) >= minBlobStringLen {
				format, _ := audioMap["format"].(string)
				media := "audio"
				if format != "" {
					media = "audio/" + format
				}
				audioMap["data"] = fmt.Sprintf("(%s, %d bytes)", media, decodedBase64Len(data))
				changed = true
			}
		}
		for k, val := range x {
			if kind, ok := rawBlobFields[k]; ok {
				if s, ok := val.(string); ok {
					if rep, replaced := scrubDataURL(s); replaced {
						x[k] = rep
						changed = true
						continue
					}
					if len(s) >= minBlobStringLen && looksLikeBase64(s) {
						x[k] = fmt.Sprintf("(%s, %d bytes)", kind, decodedBase64Len(s))
						changed = true
						continue
					}
				}
			}
			if kind, ok := rawBlobArrayFields[k]; ok {
				if arr, ok := val.([]any); ok {
					for i, elem := range arr {
						s, ok := elem.(string)
						if !ok {
							continue
						}
						if rep, replaced := scrubDataURL(s); replaced {
							arr[i] = rep
							changed = true
						} else if len(s) >= minBlobStringLen && looksLikeBase64(s) {
							arr[i] = fmt.Sprintf("(%s, %d bytes)", kind, decodedBase64Len(s))
							changed = true
						}
					}
					continue
				}
			}
			nv, c := scrubTraceValue(val)
			if c {
				x[k] = nv
				changed = true
			}
		}
		return x, changed
	default:
		return v, false
	}
}

func scrubDataURL(s string) (string, bool) {
	if !strings.HasPrefix(s, "data:") {
		return "", false
	}
	idx := strings.Index(s, ";base64,")
	if idx < 0 {
		return "", false
	}
	payload := s[idx+len(";base64,"):]
	if len(payload) < minBlobStringLen {
		return "", false
	}
	media := s[len("data:"):idx]
	if media == "" {
		media = "application/octet-stream"
	}
	return fmt.Sprintf("(%s, %d bytes)", media, decodedBase64Len(payload)), true
}

func decodedBase64Len(s string) int {
	n := len(s)
	for n > 0 && s[n-1] == '=' {
		n--
	}
	return (n * 3) / 4
}

func looksLikeBase64(s string) bool {
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "/") {
		return false
	}
	// Sample up to the first 128 characters to avoid scanning huge strings character by character.
	sample := s
	if len(sample) > 128 {
		sample = sample[:128]
	}
	for i := 0; i < len(sample); i++ {
		c := sample[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' || c == '-' || c == '_' || c == '=' || c == '\n' || c == '\r' {
			continue
		}
		return false
	}
	return true
}
