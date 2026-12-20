<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { live } from '#lib/live/events.svelte.js';
	import { CpuPolicy, MemoryPolicy, type Affinity } from '#lib/proto/nebu/v1/affinity_pb.js';
	import type { CacheDomain, NumaNode } from '#lib/proto/nebu/v1/host_pb.js';
	import FieldRow from '#lib/ui/fields/FieldRow.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';

	let {
		affinity = $bindable(),
		deviceIds = []
	}: {
		affinity: Affinity;
		deviceIds?: string[];
	} = $props();

	const cpuPolicyOptions = [
		{ value: CpuPolicy.UNSPECIFIED, label: 'None', description: 'Leave OS scheduler affinity unchanged' },
		{ value: CpuPolicy.GPU_LOCAL, label: 'GPU local', description: 'Bind to CPUs on the GPU PCIe NUMA node' },
		{ value: CpuPolicy.ALL, label: 'All CPUs', description: 'Allow all container CPUs (optionally physical cores only)' }
	];
	const memoryPolicyOptions = [
		{ value: MemoryPolicy.UNSPECIFIED, label: 'None', description: 'Leave OS default memory policy unchanged' },
		{ value: MemoryPolicy.BIND, label: 'Bind', description: 'Restrict allocations strictly to target NUMA node(s)' },
		{ value: MemoryPolicy.PREFERRED, label: 'Preferred', description: 'Prefer target NUMA node(s), spilling remotely if full' },
		{ value: MemoryPolicy.INTERLEAVE, label: 'Interleave', description: 'Round-robin pages across target NUMA node(s)' }
	];

	function parseRanges(raw: string): number[] {
		const ids = new Set<number>();
		for (const part of raw.split(/[\s,]+/)) {
			const token = part.trim();
			if (!token) continue;
			const dash = token.indexOf('-');
			if (dash > 0) {
				const a = Number(token.slice(0, dash));
				const b = Number(token.slice(dash + 1));
				if (Number.isInteger(a) && Number.isInteger(b) && a >= 0 && b >= a && b - a <= 256) {
					for (let n = a; n <= b; n++) ids.add(n);
				}
			} else {
				const n = Number(token);
				if (Number.isInteger(n) && n >= 0) ids.add(n);
			}
		}
		return [...ids].sort((a, b) => a - b);
	}

	function formatRanges(ids: number[]): string {
		if (!ids.length) return '';
		const sorted = [...new Set(ids)].sort((a, b) => a - b);
		const parts: string[] = [];
		let start = sorted[0]!;
		let prev = start;
		for (let i = 1; i < sorted.length; i++) {
			const cur = sorted[i]!;
			if (cur === prev + 1) {
				prev = cur;
				continue;
			}
			parts.push(start === prev ? String(start) : `${start}-${prev}`);
			start = prev = cur;
		}
		parts.push(start === prev ? String(start) : `${start}-${prev}`);
		return parts.join(',');
	}

	function formatL3(sizeBytes: bigint): string {
		if (sizeBytes <= 0n) return '';
		const mib = 1024n * 1024n;
		if (sizeBytes >= mib) {
			return sizeBytes % mib === 0n ? `${Number(sizeBytes / mib)} MiB L3` : `${(Number(sizeBytes) / Number(mib)).toFixed(1)} MiB L3`;
		}
		if (sizeBytes >= 1024n) return `${Math.round(Number(sizeBytes) / 1024)} KiB L3`;
		return `${Number(sizeBytes)} B L3`;
	}

	// Targeted NUMA nodes whose cache domains apply to this affinity setting
	const targetNodes = $derived.by((): NumaNode[] => {
		const nodes = live.host?.numa?.nodes ?? [];
		if (!nodes.length) return [];
		const raw = affinity.numaNode.trim();
		if (raw !== '' && raw.toLowerCase() !== 'auto') {
			const wanted = new Set(parseRanges(raw));
			const matched = nodes.filter((n) => wanted.has(n.id));
			if (matched.length) return matched;
		}
		if (deviceIds.length > 0 && live.host?.devices.length) {
			const devSet = new Set(deviceIds);
			const gpuNodes = new Set<number>();
			for (const d of live.host.devices) {
				if (!devSet.has(d.id) && !devSet.has(d.poolId)) continue;
				const n = Number(d.facts['numa_node']);
				if (Number.isInteger(n) && n >= 0) gpuNodes.add(n);
			}
			if (gpuNodes.size > 0) {
				const matched = nodes.filter((n) => gpuNodes.has(n.id));
				if (matched.length) return matched;
			}
		}
		return nodes;
	});

	// Deduplicated cache domain choices across targeted NUMA nodes, ordered by domain ID
	const domainChoices = $derived.by((): CacheDomain[] => {
		const byId = new Map<number, CacheDomain>();
		for (const node of targetNodes) {
			for (const cd of node.cacheDomains) {
				if (!byId.has(cd.id)) byId.set(cd.id, cd);
			}
		}
		return [...byId.values()].sort((a, b) => a.id - b.id);
	});

	const selectedDomains = $derived(new Set(parseRanges(affinity.cacheDomains)));

	function toggleDomain(id: number) {
		const next = new Set(selectedDomains);
		if (next.has(id)) next.delete(id);
		else next.add(id);
		affinity.cacheDomains = formatRanges([...next]);
	}

	function domainChipLabel(cd: CacheDomain): string {
		const cores = cd.physicalCpus.length || cd.cpus.length;
		const details = [formatL3(cd.sizeBytes), cores ? `${cores}c` : ''].filter(Boolean).join(', ');
		return details ? `CCD ${cd.id} (${details})` : `CCD ${cd.id}`;
	}

	const memPolicyBlocked = $derived(
		affinity.memoryPolicy !== MemoryPolicy.UNSPECIFIED &&
			live.host?.numa !== undefined &&
			!live.host.numa.memoryPolicyPermitted
	);
	const cpuPolicyBlocked = $derived(
		(affinity.cpuPolicy !== CpuPolicy.UNSPECIFIED || affinity.physicalCoresOnly || affinity.cacheDomains.trim() !== '') &&
			live.host?.numa !== undefined &&
			!live.host.numa.cpuAffinityPermitted
	);
</script>

<FieldRow>
	<Select bind:value={affinity.cpuPolicy} options={cpuPolicyOptions} label="CPU policy" />
	<Select bind:value={affinity.memoryPolicy} options={memoryPolicyOptions} label="Memory policy" />
</FieldRow>
<FieldRow>
	<Text bind:value={affinity.numaNode} label="NUMA node" placeholder="auto" max={64} mono info="Leave empty or auto to resolve from GPU PCIe locality, or enter node IDs such as 0 or 0,1" />
	<Text bind:value={affinity.cacheDomains} label="Cache domains" placeholder="all" max={64} mono info="Target L3/CCD cache domain IDs within the resolved NUMA node(s), such as 0 or 0-3" />
</FieldRow>
{#if domainChoices.length > 0}
	<div class="domains">
		<div class="domains-head">
			<span class="caption">
				Probed on {targetNodes.length === 1 ? `node ${targetNodes[0]!.id}` : `nodes ${formatRanges(targetNodes.map((n) => n.id))}`} · click to toggle
			</span>
			{#if affinity.cacheDomains.trim() !== ''}
				<NeoButton text onclick={() => (affinity.cacheDomains = '')}>All domains</NeoButton>
			{/if}
		</div>
		<div class="chips">
			{#each domainChoices as cd (cd.id)}
				{@const active = selectedDomains.has(cd.id)}
				<NeoButton
					toggle
					checked={active}
					elevation={active ? -1 : 1}
					color={active ? 'primary' : undefined}
					title={`Logical CPUs ${formatRanges(cd.cpus)}`}
					onclick={() => toggleDomain(cd.id)}
				>
					{domainChipLabel(cd)}
				</NeoButton>
			{/each}
		</div>
	</div>
{/if}
<FieldRow>
	<Switch bind:checked={affinity.physicalCoresOnly} label="Physical cores only" info="Pin to one logical CPU per physical core, excluding SMT siblings" />
	<Switch bind:checked={affinity.strict} label="Strict enforcement" info="Fail launch instead of degrading when the host or container cannot apply the requested policy" />
</FieldRow>
{#if cpuPolicyBlocked}
	<p class="error-text secondary">CPU affinity is blocked in this container ({live.host?.numa?.cpuAffinityError}).</p>
{/if}
{#if memPolicyBlocked}
	<p class="error-text secondary">NUMA memory policy is blocked in this container ({live.host?.numa?.memoryPolicyError}). Grant CAP_SYS_NICE or permit set_mempolicy in seccomp.</p>
{/if}

<style>
	.domains {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		min-width: 0;
	}
	.domains-head {
		display: flex;
		flex-wrap: wrap;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
	}
	.chips {
		display: flex;
		flex-wrap: wrap;
		gap: 6px;
	}
	.chips :global(.neo-button) {
		--neo-btn-padding: 0.25rem 0.625rem;
		font-size: var(--nebu-text-caption);
	}
</style>
