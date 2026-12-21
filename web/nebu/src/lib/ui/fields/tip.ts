// Formats a structured two-line field tooltip: field name on line 1, brief summary on line 2.
export function fieldTip(field: string, summary?: string): string {
	const s = summary?.trim();
	return s ? `${field}\n${s}` : field;
}

export type ParsedTip = { head: string; body: string } | { head?: undefined; body: string };

// Splits a two-line "<field>\n<summary>" tooltip for monospace/body rendering, leaving prose and multi-line notes intact.
export function parseTip(text: string | undefined): ParsedTip {
	if (!text) return { body: '' };
	const idx = text.indexOf('\n');
	if (idx <= 0) return { body: text };
	const head = text.slice(0, idx).trim();
	const body = text.slice(idx + 1).trim();
	if (!head || !body || body.includes('\n') || /\s/.test(head)) return { body: text };
	return { head, body };
}
