/** Shared display helpers. */

export function timeAgo(iso: string | undefined): string {
	if (!iso) return "—";
	const then = new Date(iso).getTime();
	if (Number.isNaN(then)) return "—";
	const seconds = Math.max(0, Math.floor((Date.now() - then) / 1000));
	if (seconds < 60) return `${seconds}s ago`;
	const minutes = Math.floor(seconds / 60);
	if (minutes < 60) return `${minutes}m ago`;
	const hours = Math.floor(minutes / 60);
	if (hours < 24) return `${hours}h ago`;
	return `${Math.floor(hours / 24)}d ago`;
}

export function statusTone(status: string): string {
	switch (status) {
		case "completed":
			return "bg-emerald-100 text-emerald-800";
		case "failed":
			return "bg-red-100 text-red-800";
		case "processing":
			return "bg-blue-100 text-blue-800";
		case "queued":
			return "bg-amber-100 text-amber-800";
		case "cancelled":
		case "dropped":
			return "bg-neutral-200 text-neutral-600";
		default:
			return "bg-neutral-100 text-neutral-700";
	}
}
