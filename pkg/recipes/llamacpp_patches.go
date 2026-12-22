package recipes

// embed bundles the optional Chonk and PR #10 unified diffs into the binary.
import _ "embed"

// The changes nebu makes to llama-server's slot scheduling. Both only change which slot a request takes and when an
// idle slot gives up its cells, so both are optional: a source no form of them fits builds without them.
//
// Each comes in more than one form because upstream moved the code under them. Slot selection left
// server-context.cpp for server-slot-sched.cpp on 2026-11-15 (ggml-org/llama.cpp#32154), and the launch's saving of
// idle slots became cache_idle_slots on 2026-11-24 (#30997). The first form of each is written against the source
// as it is now, the later ones against the source before each move, so every revision either patch was ever
// written for still takes it. A hunk carries only the lines around the change that name it, since every further
// line of context is one more line upstream can reword

// Yields a slot whose cache a request would mostly discard to an empty slot, so conversations stop evicting each
// other. The source since #32154, where slot selection is server_slot_sched::select
const llamaEmptySlotFirst = `--- a/tools/server/server-slot-sched.cpp
+++ b/tools/server/server-slot-sched.cpp
@@ -424,6 +424,18 @@
             if (f_keep < 0.5f) {
                 update_cache = true;
             }
+
+            // a weak match would evict most of this slot's conversation while an empty slot sits idle,
+            // so the empty slot takes the request and this cache stays with its own conversation
+            if (f_keep < 0.5f && task.id_slot == -1) {
+                for (const auto & slot : slots) {
+                    if (!slot.is_processing && slot.prompt->tokens.empty()) {
+                        SLT_INF(slot, "selected empty slot over a weak match, f_sim_best = %.3f, f_keep = %.3f\n", f_sim_best, f_keep);
+                        ret = nullptr;
+                        break;
+                    }
+                }
+            }
         }
     }
 
`

// The same yield before #32154, where slot selection was get_available_slot in server-context.cpp
const llamaEmptySlotFirstBefore32154 = `--- a/tools/server/server-context.cpp
+++ b/tools/server/server-context.cpp
@@ -1856,9 +1856,21 @@
                             f_sim_best, slot_prompt_similarity, f_keep);
                 }
 
                 // if we are about to lose a large portion of the existing context - save it in the prompt cache
                 if (f_keep < 0.5f) {
                     update_cache = true;
                 }
+
+                // a weak match would evict most of this slot's conversation while an empty slot sits idle,
+                // so the empty slot takes the request and this cache stays with its own conversation
+                if (f_keep < 0.5f && task.id_slot == -1) {
+                    for (server_slot & slot : slots) {
+                        if (!slot.is_processing() && slot.prompt.tokens.empty()) {
+                            SLT_INF(slot, "selected empty slot over a weak match, f_sim_best = %.3f, f_keep = %.3f\n", f_sim_best, f_keep);
+                            ret = nullptr;
+                            break;
+                        }
+                    }
+                }
             }
         }
`

// Keeps idle slots of a unified cache in place, the least recently used moving to the prompt cache for room. The
// launch no longer saves and clears them, a prompt whose cached state comes back first moves out as many as its
// tokens need, and the slot that gives up its cells is the one used longest ago, saved before it is cleared. The
// source since #30997, where the launch calls cache_idle_slots
const llamaResidentIdleSlots = `--- a/tools/server/server-context.cpp
+++ b/tools/server/server-context.cpp
@@ -1867,4 +1867,19 @@
         const int64_t t_start = ggml_time_us();
 
+        // a unified KV cache holds the prompt only in the cells other slots leave it, so idle ones move to
+        // the prompt cache, the least recently used first, before the state cached for this prompt comes back
+        while (params_base.kv_unified) {
+            size_t n_held = 0;
+            for (auto & other : slots) {
+                if (&other != &slot) {
+                    n_held += other.prompt.n_tokens();
+                }
+            }
+
+            if (n_held + task.tokens.size() <= (size_t) n_ctx || !try_clear_idle_slots(&slot)) {
+                break;
+            }
+        }
+
         slot.prompt_save(*prompt_cache);
 
@@ -1892,34 +1907,40 @@
     }
 
-    // return true if at least one slot has been cleared
-    // TODO: improve logic
-    //       - smarter decision which slot to clear (LRU or longest prompt?)
-    //       - move slot to level 2 cache instead of removing?
-    //       - instead of purging, try to store and resume later?
-    bool try_clear_idle_slots() {
-        bool res = false;
-
+    // return true if a slot has been cleared
+    // the idle slot used longest ago, other than the one to keep, gives up its cells, its state moved to
+    // the prompt cache so its conversation resumes from there instead of being processed again
+    bool try_clear_idle_slots(const server_slot * keep = nullptr) {
         if (!params_base.kv_unified) {
-            return res;
+            return false;
         }
 
+        server_slot * lru = nullptr;
+
         for (auto & slot : slots) {
-            if (slot.is_processing()) {
+            if (&slot == keep || slot.is_processing() || slot.prompt.n_tokens() == 0) {
                 continue;
             }
 
-            if (slot.prompt.n_tokens() > 0) {
-                SRV_WRN("purging slot %d with %zu tokens\n", slot.id, slot.prompt.tokens.size());
+            if (lru == nullptr || slot.t_last_used < lru->t_last_used) {
+                lru = &slot;
+            }
+        }
 
-                slot.prompt_clear();
+        if (lru == nullptr) {
+            return false;
+        }
 
-                res = true;
+        // clear slots one by one
+        if (params_base.cache_idle_slots && prompt_cache && lru->prompt_save(*prompt_cache)) {
+            prompt_cache->update();
 
-                // clear slots one by one
-                break;
-            }
+            SRV_WRN("moved slot %d with %zu tokens to the prompt cache\n", lru->id, lru->prompt.tokens.size());
+        } else {
+            SRV_WRN("clearing slot %d with %zu tokens, the prompt cache holds its state already or cannot take it\n", lru->id, lru->prompt.tokens.size());
         }
 
-        return res;
+        lru->prompt_clear();
+
+        return true;
     }
 
@@ -3076,5 +3097,9 @@
                     }
 
-                    cache_idle_slots();
+                    // with a unified KV cache an idle slot keeps its cells and its conversation resumes in place,
+                    // try_clear_idle_slots moving it to the prompt cache once a running slot needs the room
+                    if (!params_base.kv_unified) {
+                        cache_idle_slots();
+                    }
                 } break;
             case SERVER_TASK_TYPE_CANCEL:
`

// The same change between #32154 and #30997, where the launch saved idle slots in a loop of its own
const llamaResidentIdleSlotsBefore30997 = `--- a/tools/server/server-context.cpp
+++ b/tools/server/server-context.cpp
@@ -1831,4 +1831,19 @@
         const int64_t t_start = ggml_time_us();
 
+        // a unified KV cache holds the prompt only in the cells other slots leave it, so idle ones move to
+        // the prompt cache, the least recently used first, before the state cached for this prompt comes back
+        while (params_base.kv_unified) {
+            size_t n_held = 0;
+            for (auto & other : slots) {
+                if (&other != &slot) {
+                    n_held += other.prompt.n_tokens();
+                }
+            }
+
+            if (n_held + task.tokens.size() <= (size_t) n_ctx || !try_clear_idle_slots(&slot)) {
+                break;
+            }
+        }
+
         slot.prompt_save(*prompt_cache);
 
@@ -1842,34 +1857,40 @@
     }
 
-    // return true if at least one slot has been cleared
-    // TODO: improve logic
-    //       - smarter decision which slot to clear (LRU or longest prompt?)
-    //       - move slot to level 2 cache instead of removing?
-    //       - instead of purging, try to store and resume later?
-    bool try_clear_idle_slots() {
-        bool res = false;
-
+    // return true if a slot has been cleared
+    // the idle slot used longest ago, other than the one to keep, gives up its cells, its state moved to
+    // the prompt cache so its conversation resumes from there instead of being processed again
+    bool try_clear_idle_slots(const server_slot * keep = nullptr) {
         if (!params_base.kv_unified) {
-            return res;
+            return false;
         }
 
+        server_slot * lru = nullptr;
+
         for (auto & slot : slots) {
-            if (slot.is_processing()) {
+            if (&slot == keep || slot.is_processing() || slot.prompt.n_tokens() == 0) {
                 continue;
             }
 
-            if (slot.prompt.n_tokens() > 0) {
-                SRV_WRN("purging slot %d with %zu tokens\n", slot.id, slot.prompt.tokens.size());
+            if (lru == nullptr || slot.t_last_used < lru->t_last_used) {
+                lru = &slot;
+            }
+        }
 
-                slot.prompt_clear();
+        if (lru == nullptr) {
+            return false;
+        }
 
-                res = true;
+        // clear slots one by one
+        if (params_base.cache_idle_slots && prompt_cache && lru->prompt_save(*prompt_cache)) {
+            prompt_cache->update();
 
-                // clear slots one by one
-                break;
-            }
+            SRV_WRN("moved slot %d with %zu tokens to the prompt cache\n", lru->id, lru->prompt.tokens.size());
+        } else {
+            SRV_WRN("clearing slot %d with %zu tokens, the prompt cache holds its state already or cannot take it\n", lru->id, lru->prompt.tokens.size());
         }
 
-        return res;
+        lru->prompt_clear();
+
+        return true;
     }
 
@@ -3023,5 +3044,7 @@
                     }
 
-                    if (params_base.cache_idle_slots) {
+                    // with a unified KV cache an idle slot keeps its cells and its conversation resumes in place,
+                    // try_clear_idle_slots moving it to the prompt cache once a running slot needs the room
+                    if (params_base.cache_idle_slots && !params_base.kv_unified) {
                         for (auto & slot : slots) {
                             if (!slot.is_processing()) {
`

// The same change before #32154, where get_available_slot loaded the prompt cache itself
const llamaResidentIdleSlotsBefore32154 = `--- a/tools/server/server-context.cpp
+++ b/tools/server/server-context.cpp
@@ -1666,7 +1666,7 @@
                 params_base.cache_idle_slots = false;
             } else {
                 if (params_base.kv_unified) {
-                    SRV_TRC("%s", "idle slots will be saved to prompt cache and cleared upon starting a new task\n");
+                    SRV_TRC("%s", "idle slots keep their cells until a running slot needs them, then move to the prompt cache\n");
                 } else {
                     // without a unified KV cache, clearing a slot frees no reusable room, so we only
                     // publish a RAM-cache copy of idle slots (their KV stays in VRAM) [TAG_IDLE_SLOT_CLEAR]
@@ -1902,8 +1902,32 @@
 
                 ret->prompt_save(*prompt_cache);
 
+                // a unified KV cache holds the prompt only in the cells other slots leave it, so idle ones move to
+                // the prompt cache, the least recently used first, before the state cached for this prompt comes back
+                while (params_base.kv_unified) {
+                    size_t n_held = 0;
+                    for (auto & slot : slots) {
+                        if (&slot != ret) {
+                            n_held += slot.prompt.n_tokens();
+                        }
+                    }
+
+                    if (n_held + task.tokens.size() <= (size_t) n_ctx || !try_clear_idle_slots(ret)) {
+                        break;
+                    }
+                }
+
                 if (!ret->prompt_load(*prompt_cache, task.tokens)) {
                     ret->prompt_clear();
+
+                    // a cached state longer than the prompt needs more cells than the prompt does
+                    while (try_clear_idle_slots(ret)) {
+                        if (ret->prompt_load(*prompt_cache, task.tokens)) {
+                            break;
+                        }
+
+                        ret->prompt_clear();
+                    }
                 }
 
                 prompt_cache->update();
@@ -1915,36 +1939,42 @@
         return ret;
     }
 
-    // return true if at least one slot has been cleared
-    // TODO: improve logic
-    //       - smarter decision which slot to clear (LRU or longest prompt?)
-    //       - move slot to level 2 cache instead of removing?
-    //       - instead of purging, try to store and resume later?
-    bool try_clear_idle_slots() {
-        bool res = false;
-
+    // return true if a slot has been cleared
+    // the idle slot used longest ago, other than the one to keep, gives up its cells, its state moved to
+    // the prompt cache so its conversation resumes from there instead of being processed again
+    bool try_clear_idle_slots(const server_slot * keep = nullptr) {
         if (!params_base.kv_unified) {
-            return res;
+            return false;
         }
 
+        server_slot * lru = nullptr;
+
         for (auto & slot : slots) {
-            if (slot.is_processing()) {
+            if (&slot == keep || slot.is_processing() || slot.prompt.n_tokens() == 0) {
                 continue;
             }
 
-            if (slot.prompt.n_tokens() > 0) {
-                SRV_WRN("purging slot %d with %zu tokens\n", slot.id, slot.prompt.tokens.size());
+            if (lru == nullptr || slot.t_last_used < lru->t_last_used) {
+                lru = &slot;
+            }
+        }
 
-                slot.prompt_clear();
+        if (lru == nullptr) {
+            return false;
+        }
 
-                res = true;
+        // clear slots one by one
+        if (prompt_cache && lru->prompt_save(*prompt_cache)) {
+            prompt_cache->update();
 
-                // clear slots one by one
-                break;
-            }
+            SRV_WRN("moved slot %d with %zu tokens to the prompt cache\n", lru->id, lru->prompt.tokens.size());
+        } else {
+            SRV_WRN("clearing slot %d with %zu tokens, the prompt cache holds its state already or cannot take it\n", lru->id, lru->prompt.tokens.size());
         }
 
-        return res;
+        lru->prompt_clear();
+
+        return true;
     }
 
     std::vector<common_adapter_lora_info> construct_lora_list(const std::map<int, float> & config) const {
@@ -3080,7 +3110,9 @@
                         break; // drop the task
                     }
 
-                    if (params_base.cache_idle_slots) {
+                    // with a unified KV cache an idle slot keeps its cells and its conversation resumes in place,
+                    // try_clear_idle_slots moving it to the prompt cache once a running slot needs the room
+                    if (params_base.cache_idle_slots && !params_base.kv_unified) {
                         for (auto & slot : slots) {
                             if (!slot.is_processing()) {
                                 SLT_TRC(slot, "%s", "saving idle slot to prompt cache\n");
@@ -3089,11 +3121,6 @@
                                     SLT_DBG(slot, "%s", "__TEST_TAG_CACHE_IDLE_SLOT__\n");
                                     prompt_cache->update();
                                 }
-
-                                if (params_base.kv_unified) {
-                                    // [TAG_IDLE_SLOT_CLEAR]
-                                    slot.prompt_clear();
-                                }
                             }
                         }
                     }
`

// Optional opt-in patches targeting llama.cpp base commit 80ca635e13fe0baadbb82861e5937b0400ce7ba2.

//go:embed patches/llama-mmap-prefetch.patch
var llamaMmapPrefetchPatch []byte

//go:embed patches/llama-cuda-int64-offsets.patch
var llamaCudaInt64OffsetsPatch []byte

//go:embed patches/chonk-argmax-parity.patch
var chonkArgmaxParityPatch []byte

//go:embed patches/chonk-lightning-indexer-f32.patch
var chonkLightningIndexerF32Patch []byte

//go:embed patches/chonk-cache-fill.patch
var chonkCacheFillPatch []byte

//go:embed patches/chonk-v1.1.patch
var chonkV1CorePatch []byte

//go:embed patches/chonk-v2-broadening.patch
var chonkV2BroadeningPatch []byte

//go:embed patches/chonk-v2-sniper-strikes.patch
var chonkV2SniperStrikesPatch []byte

//go:embed patches/chonk-low-ram.patch
var chonkLowRamPatch []byte

func (LlamaCpp) Patches() []Patch {
	return []Patch{
		{
			ID: "server-empty-slot-first", Description: "A request that would discard most of a slot's cache takes an empty slot instead", Optional: true,
			Content: []byte(llamaEmptySlotFirst), Older: [][]byte{[]byte(llamaEmptySlotFirstBefore32154)},
		},
		{
			ID: "server-resident-idle-slots", Description: "Idle slots of a unified cache keep their cells until a running slot needs the room", Optional: true,
			Content: []byte(llamaResidentIdleSlots), Older: [][]byte{[]byte(llamaResidentIdleSlotsBefore30997), []byte(llamaResidentIdleSlotsBefore32154)},
		},
		{
			ID: "llama-mmap-prefetch", Description: "Prefetch mmap weight ranges with llama_prefetch before tensor upload (targets base 80ca635e)", OptIn: true,
			Content: llamaMmapPrefetchPatch,
		},
		{
			ID: "llama-cuda-int64-offsets", Description: "Use 64-bit weight block offsets in CUDA MMVQ and MMQ kernels to prevent int32 overflow on large MoE caches (targets base 80ca635e)", OptIn: true,
			Content: llamaCudaInt64OffsetsPatch,
		},
		{
			ID: "chonk-argmax-parity", Description: "Match CPU greedy argmax tie-breaking and leading-NaN handling on CUDA (targets base 80ca635e)", OptIn: true,
			Content: chonkArgmaxParityPatch,
		},
		{
			ID: "chonk-lightning-indexer-f32", Description: "Stage non-F16/E4M3 lightning indexer keys in float32 to avoid half overflow (targets base 80ca635e)", OptIn: true,
			Content: chonkLightningIndexerF32Patch,
		},
		{
			ID: "chonk-cache-fill", Description: "Use warp ballot skip, streaming __ldcs loads, and tunable CTAs in CUDA cache_fill (targets base 80ca635e)", OptIn: true,
			Content: chonkCacheFillPatch,
		},
		{
			ID: "chonk-v1-core", Description: "Apply chonk.cpp v1.1 core NemoChonk and MoE cache patch bundle (targets base 80ca635e)", OptIn: true,
			Content: chonkV1CorePatch,
		},
		{
			ID: "chonk-v2-broadening", Description: "Apply chonk.cpp v2 broadening patch on top of chonk-v1-core (targets base 80ca635e)", OptIn: true,
			Content: chonkV2BroadeningPatch,
		},
		{
			ID: "chonk-v2-sniper-strikes", Description: "Apply chonk.cpp v2 sniper-strikes patch on top of chonk-v1-core and chonk-v2-broadening (targets base 80ca635e)", OptIn: true,
			Content: chonkV2SniperStrikesPatch,
		},
		{
			ID: "chonk-low-ram", Description: "Apply PR #10 low-RAM page-cache prefetch and pinned-expert override patch on top of chonk v2 (targets base 80ca635e)", OptIn: true,
			Content: chonkLowRamPatch,
		},
	}
}
