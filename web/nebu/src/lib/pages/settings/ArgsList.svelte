<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoInput } from '#lib/neo/inputs/index.js';
	import FieldLabel from '#lib/ui/fields/FieldLabel.svelte';
	import { formatCommandPreview, splitCommandLine } from '#lib/pages/settings/toolHelpers.js';
	import ArrowDownIcon from 'phosphor-svelte/lib/ArrowDownIcon';
	import ArrowUpIcon from 'phosphor-svelte/lib/ArrowUpIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import XIcon from 'phosphor-svelte/lib/XIcon';

	// Ordered CLI argument list supporting duplicate flags (e.g. multiple -e), commas inside values,
	// inline editing, reordering, and pasting multiple shell-quoted tokens at once.
	let {
		value = $bindable<string[]>([]),
		command = '',
		label = 'Arguments',
		info = 'Passed directly to the command without a shell. Duplicate flags and commas are preserved.',
		disabled = false
	}: { value?: string[]; command?: string; label?: string; info?: string; disabled?: boolean } = $props();

	let nextId = 1;
	type Row = { id: number; text: string };
	let rows = $state<Row[]>(value.map((text) => ({ id: nextId++, text })));
	let draft = $state('');

	const preview = $derived(formatCommandPreview(command, value));

	function sync(nextRows: Row[]) {
		rows = nextRows;
		value = nextRows.map((r) => r.text).filter((s) => s.trim() !== '');
	}

	function addDraft() {
		const raw = draft.trim();
		if (!raw) return;
		// When adding via Enter or button, preserve a single token verbatim unless it clearly contains
		// unquoted whitespace separating multiple flags (e.g. pasted "-i --rm -e TOKEN").
		const tokens = /\s/.test(raw) ? splitCommandLine(raw) : [raw];
		if (!tokens.length) return;
		sync([...rows, ...tokens.map((text) => ({ id: nextId++, text }))]);
		draft = '';
	}

	function updateRow(id: number, text: string) {
		sync(rows.map((r) => (r.id === id ? { ...r, text } : r)));
	}

	function removeRow(id: number) {
		sync(rows.filter((r) => r.id !== id));
	}

	function move(index: number, delta: -1 | 1) {
		const target = index + delta;
		if (target < 0 || target >= rows.length) return;
		const copy = [...rows];
		const [item] = copy.splice(index, 1);
		copy.splice(target, 0, item!);
		sync(copy);
	}

	function onkeydown(e: KeyboardEvent) {
		if (e.key === 'Enter') {
			e.preventDefault();
			addDraft();
		}
	}
</script>

<div class="field">
	<FieldLabel {label} {info} />

	{#if rows.length}
		<div class="rows">
			{#each rows as row, i (row.id)}
				<div class="arg-row">
					<span class="idx mono">{i + 1}</span>
					<NeoInput
						value={row.text}
						oninput={(e) => updateRow(row.id, (e.currentTarget as HTMLInputElement).value)}
						{disabled}
						elevation={-1}
						floating={false}
						width="100%"
						class="mono-input"
						aria-label="Argument {i + 1}"
					/>
					<div class="controls">
						<NeoButton text aria-label="Move up" title="Move up" disabled={disabled || i === 0} onclick={() => move(i, -1)}>
							{#snippet icon()}<ArrowUpIcon size={14} />{/snippet}
						</NeoButton>
						<NeoButton text aria-label="Move down" title="Move down" disabled={disabled || i === rows.length - 1} onclick={() => move(i, 1)}>
							{#snippet icon()}<ArrowDownIcon size={14} />{/snippet}
						</NeoButton>
						<NeoButton text aria-label="Remove argument" title="Remove" {disabled} onclick={() => removeRow(row.id)}>
							{#snippet icon()}<XIcon size={14} />{/snippet}
						</NeoButton>
					</div>
				</div>
			{/each}
		</div>
	{/if}

	<div class="add-row">
		<NeoInput
			bind:value={draft}
			{disabled}
			elevation={-1}
			floating={false}
			width="100%"
			placeholder="Add argument or paste flags (e.g. -i --rm -e GITHUB_TOKEN)"
			class="mono-input"
			{onkeydown}
			aria-label="New argument"
		/>
		<NeoButton elevation={1} disabled={disabled || !draft.trim()} onclick={addDraft}>
			{#snippet icon()}<PlusIcon size={15} />{/snippet}
			Add
		</NeoButton>
	</div>

	{#if preview}
		<div class="preview screen" title="Command line preview">
			<span class="dim">$</span> {preview}
		</div>
	{/if}
</div>

<style>
	.field {
		display: flex;
		flex-direction: column;
		gap: 8px;
		min-width: 0;
	}
	.rows {
		display: flex;
		flex-direction: column;
		gap: 6px;
		min-width: 0;
	}
	.arg-row {
		display: flex;
		gap: 6px;
		align-items: center;
		min-width: 0;
	}
	.idx {
		flex: 0 0 2ch;
		color: var(--nebu-text-faint);
		text-align: right;
		font-size: var(--nebu-text-caption);
		user-select: none;
	}
	.arg-row :global(.neo-input-group),
	.add-row :global(.neo-input-group) {
		flex: 1 1 0;
		min-width: 0;
	}
	.field :global(.mono-input .neo-input) {
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-secondary);
	}
	.controls {
		display: inline-flex;
		flex: 0 0 auto;
		align-items: center;
		gap: 2px;
	}
	.add-row {
		display: flex;
		gap: 8px;
		align-items: center;
		min-width: 0;
	}
	.preview {
		padding: 8px 12px;
		font-size: var(--nebu-text-caption);
		line-height: 1.45;
		overflow-x: auto;
		white-space: pre-wrap;
		overflow-wrap: anywhere;
	}
</style>
