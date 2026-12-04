import type { NeoNotificationQueued, NeoNotificationStackService } from '#lib/neo/floating/notification/index.js';

let service: NeoNotificationStackService | undefined;
const active = new Map<string, NeoNotificationQueued>();

export function bindNotifications(s: NeoNotificationStackService): void {
	service = s;
}

function add(type: 'info' | 'success' | 'warning' | 'error', title: string, content?: string): NeoNotificationQueued {
	if (!service) throw new Error('notifications are not mounted');
	const key = JSON.stringify([type, title, content]);
	const existing = active.get(key);
	if (existing) return existing;
	// Keep repeated failures from building an unbounded notification queue.
	if (active.size >= 3) {
		const first = active.entries().next().value;
		if (first) {
			active.delete(first[0]);
			first[1].cancel();
		}
	}
	const item = service.add({ type, title, content, duration: type === 'error' ? 8_000 : 4_000, close: true });
	active.set(key, item);
	void item.promise.finally(() => {
		if (active.get(key) === item) active.delete(key);
	});
	return item;
}

export const toast = {
	info: (title: string, content?: string) => add('info', title, content),
	success: (title: string, content?: string) => add('success', title, content),
	warning: (title: string, content?: string) => add('warning', title, content),
	error: (title: string, content?: string) => add('error', title, content)
};
