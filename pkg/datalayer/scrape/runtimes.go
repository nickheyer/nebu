package scrape

import "github.com/lotekrelay/nebu/pkg/datalayer"

// Runtime names the capabilities table is keyed by
const (
	RuntimeVLLM     = "vllm"
	RuntimeSGLang   = "sglang"
	RuntimeLlamaCpp = "llamacpp"
	RuntimeNeMo     = "nemo"
	RuntimeVLLMOmni = "vllm-omni"
)

// The metric names and paths each supported runtime serves
var runtimes = map[string]datalayer.MetricCapabilities{
	RuntimeVLLM: {
		QueuedRequests:       "vllm:num_requests_waiting",
		RunningRequests:      "vllm:num_requests_running",
		KVCacheUtilization:   "vllm:kv_cache_usage_perc",
		CacheConfigInfo:      "vllm:cache_config_info",
		BlockSizeLabel:       "block_size",
		NumBlocksLabel:       "num_gpu_blocks",
		LoRAInfo:             "vllm:lora_requests_info",
		MaxLoRALabel:         "max_lora",
		RunningAdaptersLabel: "running_lora_adapters",
		WaitingAdaptersLabel: "waiting_lora_adapters",
		WorkCounter:          "vllm:prompt_tokens_total",
		Path:                 "/metrics",
		HealthPath:           "/health",
	},
	RuntimeSGLang: {
		QueuedRequests:       "sglang:num_queue_reqs",
		QueuedRequestsMatch:  map[string]string{"priority": ""},
		RunningRequests:      "sglang:num_running_reqs",
		RunningRequestsMatch: map[string]string{"priority": ""},
		KVCacheUtilization:   "sglang:token_usage",
		BlockSize:            "sglang:page_size",
		NumBlocks:            "sglang:num_pages",
		ReplicaLabel:         "dp_rank",
		AdaptersPath:         "/v1/models",
		AdaptersFormat:       datalayer.AdaptersOpenAI,
		MaxLoRAPath:          "/server_info",
		MaxLoRAField:         "max_loras_per_batch",
		WorkCounter:          "sglang:num_requests_total",
		Path:                 "/metrics",
		HealthPath:           "/health",
	},
	RuntimeLlamaCpp: {
		QueuedRequests:  "llamacpp:requests_deferred",
		RunningRequests: "llamacpp:requests_processing",
		SlotsPath:       "/slots",
		AdaptersPath:    "/lora-adapters",
		AdaptersFormat:  datalayer.AdaptersLlamaCpp,
		WorkCounter:     "llamacpp:n_decode_total",
		Path:            "/metrics",
		HealthPath:      "/health",
	},
	// The plugin exports gauges of its own and none of vLLM's, every series labelled with the directory it serves
	RuntimeVLLMOmni: {
		QueuedRequests:  "vllm_omni:num_requests_waiting",
		RunningRequests: "vllm_omni:num_requests_running",
		WorkCounter:     "vllm_omni:requests_success_total",
		Path:            "/metrics",
		HealthPath:      "/health",
	},
	RuntimeNeMo: {
		QueuedRequests:  "ray_serve_deployment_queued_queries",
		RunningRequests: "ray_serve_replica_processing_queries",
		StaticCache:     true,
		WorkCounter:     "ray_serve_deployment_request_counter_total",
		Path:            "/metrics",
		HealthPath:      "/v1/health",
	},
}

// A private copy of the metric names a runtime declares, false for a runtime the table lacks
func Capabilities(runtime string) (datalayer.MetricCapabilities, bool) {
	c, ok := runtimes[runtime]
	return c.Clone(), ok
}
