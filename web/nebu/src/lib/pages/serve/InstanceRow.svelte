<script lang="ts">
	import { goto } from '$app/navigation';
	import { reason, rpc } from '#lib/api/transport.js';
	import { enumLabel } from '#lib/format.js';
	import { InstanceState, InstanceStateSchema, type Instance } from '#lib/proto/nebu/v1/instance_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import { followTask } from '#lib/state/tasks.svelte.js';
	import Confirm from '#lib/ui/Confirm.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import type { MenuItem } from '#lib/ui/Menu.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import { instanceLamp, instanceShape } from '#lib/ui/status.js';
	import { modelPhrase, startable, terminal } from '#lib/pages/serve/serve.js';

	let { instance, ondismiss, selected = false, slim = false }: { instance: Instance; ondismiss: (id: string) => void; selected?: boolean; slim?: boolean } = $props();

	const done = $derived(terminal(instance.state));
	const phrase = $derived(instance.state === InstanceState.FAILED && instance.error ? instance.error : modelPhrase(instance));
	let starting = $state(false);

	async function stop() {
		try {
			await rpc.instances.stopInstance({ id: instance.id });
		} catch (err) {
			toast.error('Stop failed', reason(err));
		}
	}

	async function start() {
		starting = true;
		try {
			const res = await rpc.instances.startInstance({ id: instance.id });
			followTask(res.task, `Start ${instance.name}`);
		} catch (err) {
			toast.error('Start failed', reason(err));
		} finally {
			starting = false;
		}
	}

	const menu = $derived.by((): MenuItem[] => {
		const items: MenuItem[] = [{ label: 'Logs', href: `/serve/${encodeURIComponent(instance.id)}?tab=logs` }];
		if (done) items.push({ label: 'Dismiss', onclick: () => ondismiss(instance.id), divider: true });
		return items;
	});
</script>

<ListRow
	lamp={instanceLamp(instance.state)}
	shape={instanceShape(instance.state)}
	primary={instance.name}
	secondary={slim ? undefined : phrase}
	secondaryKind={instance.state === InstanceState.FAILED ? 'message' : 'repo'}
	secondaryColor={instance.state === InstanceState.FAILED ? 'error' : 'muted'}
	facts={[{ value: enumLabel(InstanceStateSchema, instance.state) }]}
	{menu}
	{selected}
	onclick={() => goto(`/serve/${encodeURIComponent(instance.id)}`)}
>
	{#snippet action()}
		{#if !done}
			<Confirm label="Stop" question="Stop {instance.name}?" danger onconfirm={stop} />
		{:else if startable(instance)}
			<RowAction label="Start" loading={starting} onclick={start} />
		{/if}
	{/snippet}
</ListRow>
