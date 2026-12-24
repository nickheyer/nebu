<script lang="ts">
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { reason, rpc } from '#lib/api/transport.js';
	import { bytes } from '#lib/format.js';
	import type { CustomRuntimeFile } from '#lib/proto/nebu/v1/custom_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';

	let {
		kind,
		targetId,
		readOnly = false
	}: {
		kind: 'runtime' | 'slot';
		targetId: string;
		readOnly?: boolean;
	} = $props();

	let root = $state('');
	let files = $state<CustomRuntimeFile[]>([]);
	let loading = $state(false);
	let errText = $state('');

	let editingPath = $state('');
	let editingText = $state('');
	let editingExec = $state(false);
	let editingBinary = $state(false);
	let saving = $state(false);
	let uploading = $state(false);
	let newPath = $state('');
	let fileInput: HTMLInputElement | undefined = $state(undefined);

	async function refresh() {
		if (!targetId) return;
		loading = true;
		errText = '';
		try {
			if (kind === 'runtime') {
				const res = await rpc.custom.listRuntimeFiles({ runtimeId: targetId });
				root = res.root;
				files = res.files;
			} else {
				const res = await rpc.custom.listSlotFiles({ slotId: targetId });
				root = res.root;
				files = res.files;
			}
		} catch (err) {
			errText = reason(err);
		} finally {
			loading = false;
		}
	}

	$effect(() => {
		const _id = targetId;
		const _k = kind;
		if (_id && _k) void refresh();
	});

	async function openFile(f: CustomRuntimeFile) {
		if (f.dir) return;
		try {
			const res =
				kind === 'runtime'
					? await rpc.custom.readRuntimeFile({ runtimeId: targetId, path: f.path })
					: await rpc.custom.readSlotFile({ slotId: targetId, path: f.path });
			editingPath = res.path;
			editingExec = res.executable;
			try {
				editingText = new TextDecoder('utf-8', { fatal: true }).decode(res.content);
				editingBinary = false;
			} catch {
				editingText = '';
				editingBinary = true;
			}
		} catch (err) {
			toast.error('Could not read file', reason(err));
		}
	}

	async function saveFile() {
		const targetPath = editingPath.trim();
		if (!targetPath || readOnly) return;
		saving = true;
		try {
			const data = new TextEncoder().encode(editingText);
			if (kind === 'runtime') {
				await rpc.custom.putRuntimeFile({ runtimeId: targetId, path: targetPath, content: data, executable: editingExec });
			} else {
				await rpc.custom.putSlotFile({ slotId: targetId, path: targetPath, content: data, executable: editingExec });
			}
			toast.success(`Saved ${targetPath}`);
			await refresh();
		} catch (err) {
			toast.error('Save failed', reason(err));
		} finally {
			saving = false;
		}
	}

	async function downloadFile(f: CustomRuntimeFile) {
		try {
			const res =
				kind === 'runtime'
					? await rpc.custom.readRuntimeFile({ runtimeId: targetId, path: f.path, maxBytes: BigInt(64 * 1024 * 1024) })
					: await rpc.custom.readSlotFile({ slotId: targetId, path: f.path, maxBytes: BigInt(64 * 1024 * 1024) });
			const copy = new Uint8Array(res.content);
			const blob = new Blob([copy]);
			const url = URL.createObjectURL(blob);
			const a = document.createElement('a');
			a.href = url;
			a.download = f.path.split('/').pop() || 'file';
			a.click();
			URL.revokeObjectURL(url);
		} catch (err) {
			toast.error('Download failed', reason(err));
		}
	}

	async function deleteFile(path: string) {
		try {
			if (kind === 'runtime') {
				await rpc.custom.deleteRuntimeFile({ runtimeId: targetId, path });
			} else {
				await rpc.custom.deleteSlotFile({ slotId: targetId, path });
			}
			if (editingPath === path) editingPath = '';
			toast.success(`Deleted ${path}`);
			await refresh();
		} catch (err) {
			toast.error('Delete failed', reason(err));
		}
	}

	async function onUpload(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		const list = input.files;
		if (!list || list.length === 0 || readOnly) return;
		uploading = true;
		try {
			for (const file of Array.from(list)) {
				const buf = new Uint8Array(await file.arrayBuffer());
				const rel = newPath.trim() ? `${newPath.trim().replace(/\/+$/, '')}/${file.name}` : file.name;
				if (kind === 'runtime') {
					await rpc.custom.putRuntimeFile({ runtimeId: targetId, path: rel, content: buf, executable: file.name.endsWith('.sh') });
				} else {
					await rpc.custom.putSlotFile({ slotId: targetId, path: rel, content: buf, executable: file.name.endsWith('.sh') });
				}
			}
			toast.success(`Uploaded ${list.length} file(s)`);
			input.value = '';
			await refresh();
		} catch (err) {
			toast.error('Upload failed', reason(err));
		} finally {
			uploading = false;
		}
	}

	function startNewFile() {
		const p = newPath.trim();
		if (!p) return;
		editingPath = p;
		editingText = '';
		editingExec = p.endsWith('.sh');
		editingBinary = false;
		newPath = '';
	}
</script>

<Stack gap={16}>
	{#if root}
		<div class="root-line">
			<span class="label">Directory</span>
			<code class="root-path">{root}</code>
		</div>
	{/if}

	{#if !readOnly}
		<div class="toolbar">
			<input class="path-input" type="text" bind:value={newPath} placeholder="New file path (e.g. start.sh, config.yaml) or upload subfolder" />
			<NeoButton onclick={startNewFile} disabled={!newPath.trim()}>New file</NeoButton>
			<NeoButton color="primary" loading={uploading} onclick={() => fileInput?.click()}>Upload files</NeoButton>
			<input bind:this={fileInput} type="file" multiple style="display:none" onchange={onUpload} />
		</div>
	{/if}

	{#if errText}
		<p class="error-text">{errText}</p>
	{:else if loading && files.length === 0}
		<p class="muted">Loading files...</p>
	{:else if files.length === 0}
		<Empty text="No files yet" hint={readOnly ? 'This directory is read-only.' : 'Drop files directly into the directory on disk, upload binaries/jars, or create a file above.'} />
	{:else}
		<List head={{ primary: 'Path', facts: ['Size'] }}>
			{#each files.filter((f) => !f.dir) as f (f.path)}
				<ListRow
					primary={f.path}
					primaryKind="path"
					facts={[{ value: bytes(f.sizeBytes), mono: true }]}
					selected={editingPath === f.path}
					onclick={() => void openFile(f)}
				>
					{#snippet action()}
						<div class="row-btns">
							<RowAction label="Download" onclick={() => void downloadFile(f)} />
							{#if !readOnly}
								<Confirm label="Delete" question="Delete {f.path}?" danger onconfirm={() => deleteFile(f.path)} />
							{/if}
						</div>
					{/snippet}
				</ListRow>
			{/each}
		</List>
	{/if}

	{#if editingPath}
		<div class="editor">
			<div class="editor-head">
				<code>{editingPath}</code>
				<div class="row-btns">
					{#if !readOnly && !editingBinary}
						<label class="exec-toggle"><input type="checkbox" bind:checked={editingExec} /> executable</label>
						<NeoButton color="primary" loading={saving} onclick={() => void saveFile()}>Save file</NeoButton>
					{/if}
					<NeoButton onclick={() => (editingPath = '')}>Close</NeoButton>
				</div>
			</div>
			{#if editingBinary}
				<p class="muted">Binary file (use Download to inspect or Upload to replace).</p>
			{:else}
				<textarea class="code-box" rows={14} bind:value={editingText} readonly={readOnly} spellcheck="false"></textarea>
			{/if}
		</div>
	{/if}
</Stack>

<style>
	.root-line {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		font-size: var(--nebu-text-xs);
		color: var(--nebu-fg-muted);
	}
	.root-path {
		overflow-wrap: anywhere;
	}
	.toolbar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		flex-wrap: wrap;
	}
	.path-input {
		flex: 1 1 18rem;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-sm);
		padding: 0.45rem 0.65rem;
		border-radius: var(--nebu-radius-sm);
		border: 1px solid var(--nebu-border);
		background: var(--nebu-surface-2);
		color: var(--nebu-fg);
	}
	.row-btns {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.editor {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding: var(--nebu-space-3);
		border: 1px solid var(--nebu-border);
		border-radius: var(--nebu-radius-md);
		background: var(--nebu-surface-2);
	}
	.editor-head {
		display: flex;
		justify-content: space-between;
		align-items: center;
		gap: var(--nebu-space-2);
	}
	.exec-toggle {
		display: flex;
		align-items: center;
		gap: 0.35rem;
		font-size: var(--nebu-text-xs);
		color: var(--nebu-fg-muted);
	}
	.code-box {
		width: 100%;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-xs);
		padding: var(--nebu-space-2);
		border-radius: var(--nebu-radius-sm);
		border: 1px solid var(--nebu-border);
		background: var(--nebu-surface-1);
		color: var(--nebu-fg);
		resize: vertical;
	}
	.muted {
		color: var(--nebu-fg-muted);
		font-size: var(--nebu-text-sm);
	}
</style>
