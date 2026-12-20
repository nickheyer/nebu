import type { Component } from 'svelte';
import type { IconComponentProps } from 'phosphor-svelte';
import ChatsCircleIcon from 'phosphor-svelte/lib/ChatsCircleIcon';
import CubeIcon from 'phosphor-svelte/lib/CubeIcon';
import GearIcon from 'phosphor-svelte/lib/GearIcon';
import HardDrivesIcon from 'phosphor-svelte/lib/HardDrivesIcon';
import PlayIcon from 'phosphor-svelte/lib/PlayIcon';
import RobotIcon from 'phosphor-svelte/lib/RobotIcon';
import ShareNetworkIcon from 'phosphor-svelte/lib/ShareNetworkIcon';
import TreeStructureIcon from 'phosphor-svelte/lib/TreeStructureIcon';
import UserSoundIcon from 'phosphor-svelte/lib/UserSoundIcon';
import type { Role } from '#lib/auth/session.svelte.js';

export type NavPage = {
	id: string;
	path: string;
	label: string;
	icon: Component<IconComponentProps>;
	roles: Role[];
	match: string[];
	bottom?: boolean;
	// Whether Morpheus is offered here, on the pages whose records its tools reach
	morpheus?: boolean;
};

const operators: Role[] = ['operator', 'admin'];
const everyone: Role[] = ['inference', 'operator', 'admin'];

export const pages: NavPage[] = [
	{ id: 'host', path: '/', label: 'Host', icon: HardDrivesIcon, roles: operators, match: ['/', '/logs', '/tasks'], bottom: true, morpheus: true },
	{ id: 'chat', path: '/chat', label: 'Chat', icon: ChatsCircleIcon, roles: everyone, match: ['/chat'], bottom: true },
	{ id: 'voices', path: '/voices', label: 'Voices', icon: UserSoundIcon, roles: everyone, match: ['/voices'] },
	{ id: 'models', path: '/models', label: 'Models', icon: CubeIcon, roles: operators, match: ['/models', '/discover'], morpheus: true },
	{ id: 'serve', path: '/serve', label: 'Serve', icon: PlayIcon, roles: operators, match: ['/serve', '/runtimes', '/benchmarks'], bottom: true, morpheus: true },
	{ id: 'gateway', path: '/traffic', label: 'Gateway', icon: TreeStructureIcon, roles: operators, match: ['/gateway', '/traffic'], bottom: true, morpheus: true },
	{ id: 'mesh', path: '/mesh', label: 'Mesh', icon: ShareNetworkIcon, roles: operators, match: ['/mesh'], morpheus: true },
	{ id: 'bots', path: '/bots', label: 'Bots', icon: RobotIcon, roles: operators, match: ['/bots'] },
	{ id: 'settings', path: '/settings', label: 'Settings', icon: GearIcon, roles: ['admin'], match: ['/settings'] }
];

// The page a path belongs to, by its first segment
export function pageOf(pathname: string): NavPage | undefined {
	const first = '/' + (pathname.split('/')[1] ?? '');
	return pages.find((p) => p.match.includes(first));
}

export function allowed(role: Role): NavPage[] {
	return pages.filter((p) => p.roles.includes(role));
}

// Where a role lands after sign in
export function home(role: Role): string {
	return role === 'inference' ? '/chat' : '/';
}
