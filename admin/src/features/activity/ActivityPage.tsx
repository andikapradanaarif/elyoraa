import { createSignal, For, onSettled, Show } from "solid-js";
import { type Activity, activityApi } from "@/services/api";
import { statusTone, timeAgo } from "@/services/format";

const EVENT_TYPES = ["", "pull_request", "issue_comment", "pull_request_review", "pull_request_review_comment", "issues", "reaction"];

/** Webhook activity feed — every event the system received, newest first. */
export default function ActivityPage() {
	const [entries, setEntries] = createSignal<Activity[]>([]);
	const [error, setError] = createSignal("");
	const [repo, setRepo] = createSignal("");
	const [type, setType] = createSignal("");

	async function load() {
		try {
			const res = await activityApi.list({ repo: repo().trim(), type: type(), limit: "200" });
			setEntries(res.activities);
			setError("");
		} catch {
			setError("failed to load activity");
		}
	}

	onSettled(() => {
		void load();
		const timer = setInterval(() => void load(), 15_000);
		return () => clearInterval(timer);
	});

	function applyFilters(e: SubmitEvent) {
		e.preventDefault();
		void load();
	}

	return (
		<div>
			<h1 class="mb-4 text-lg font-semibold">Activity</h1>

			<form onSubmit={applyFilters} class="mb-4 flex flex-wrap items-end gap-2 text-sm">
				<label class="flex flex-col gap-1">
					<span class="text-xs text-neutral-500">Event type</span>
					<select
						value={type()}
						onChange={(e) => setType(e.currentTarget.value)}
						class="rounded border border-neutral-300 px-2 py-1.5"
					>
						<For each={EVENT_TYPES}>{(t) => <option value={t}>{t === "" ? "any" : t}</option>}</For>
					</select>
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-xs text-neutral-500">Repo (owner/repo)</span>
					<input
						value={repo()}
						onInput={(e) => setRepo(e.currentTarget.value)}
						placeholder="andikapradanaarif/borneo"
						class="rounded border border-neutral-300 px-2 py-1.5"
					/>
				</label>
				<button type="submit" class="rounded bg-neutral-900 px-3 py-1.5 text-white hover:bg-neutral-700">
					Apply
				</button>
			</form>

			<Show when={error()}>
				<p class="mb-3 rounded border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-800">{error()}</p>
			</Show>

			<div class="overflow-x-auto rounded-lg border border-neutral-200 bg-white">
				<table class="w-full text-sm">
					<thead>
						<tr class="border-b border-neutral-200 text-left text-xs text-neutral-500">
							<th class="px-3 py-2 font-medium">When</th>
							<th class="px-3 py-2 font-medium">Event</th>
							<th class="px-3 py-2 font-medium">Repository</th>
							<th class="px-3 py-2 font-medium">Status</th>
							<th class="px-3 py-2 font-medium">Detail</th>
						</tr>
					</thead>
					<tbody>
						<For each={entries()}>
							{(entry) => (
								<tr class="border-b border-neutral-100 last:border-0">
									<td class="px-3 py-2 whitespace-nowrap text-neutral-600">{timeAgo(entry.received_at)}</td>
									<td class="px-3 py-2">
										<span class="font-medium">{entry.event_type}</span>
										<Show when={entry.action}>
											<span class="text-neutral-500">/{entry.action}</span>
										</Show>
									</td>
									<td class="px-3 py-2 text-neutral-600">
										<Show when={entry.owner}>
											{entry.owner}/{entry.repo}
											<Show when={entry.pr_number}> #{entry.pr_number}</Show>
										</Show>
									</td>
									<td class="px-3 py-2">
										<span class={`rounded px-1.5 py-0.5 text-xs font-medium ${statusTone(entry.status)}`}>
											{entry.status || "—"}
										</span>
									</td>
									<td class="max-w-md truncate px-3 py-2 text-xs text-neutral-500" title={entry.error}>
										{entry.error || ""}
									</td>
								</tr>
							)}
						</For>
						<Show when={entries().length === 0}>
							<tr>
								<td colspan={5} class="px-3 py-8 text-center text-neutral-400">
									No activity yet.
								</td>
							</tr>
						</Show>
					</tbody>
				</table>
			</div>
		</div>
	);
}
