import { createSignal, For, onSettled, Show } from "solid-js";
import { type Job, jobsApi } from "@/services/api";
import { statusTone, timeAgo } from "@/services/format";

const STATUSES = ["", "queued", "processing", "completed", "failed", "cancelled"];
const TYPES = ["", "review", "split", "gate", "issue", "respond"];

/** Jobs table with server-side filters and a 15s polling refresh. */
export default function JobsPage() {
	const [jobs, setJobs] = createSignal<Job[]>([]);
	const [error, setError] = createSignal("");
	const [loading, setLoading] = createSignal(true);
	const [status, setStatus] = createSignal("");
	const [type, setType] = createSignal("");
	const [repo, setRepo] = createSignal("");
	const [pr, setPr] = createSignal("");

	async function load() {
		try {
			const res = await jobsApi.list({ status: status(), type: type(), repo: repo().trim(), pr: pr().trim() });
			setJobs(res.jobs);
			setError("");
		} catch {
			setError("failed to load jobs");
		} finally {
			setLoading(false);
		}
	}

	onSettled(() => {
		void load();
		const timer = setInterval(() => void load(), 15_000);
		return () => clearInterval(timer);
	});

	function applyFilters(e: SubmitEvent) {
		e.preventDefault();
		setLoading(true);
		void load();
	}

	return (
		<div>
			<div class="mb-4 flex items-center justify-between">
				<h1 class="text-lg font-semibold">Jobs</h1>
				<button
					type="button"
					onClick={() => void load()}
					class="rounded border border-neutral-300 px-2.5 py-1.5 text-sm text-neutral-600 hover:bg-neutral-100"
				>
					Refresh
				</button>
			</div>

			<form onSubmit={applyFilters} class="mb-4 flex flex-wrap items-end gap-2 text-sm">
				<label class="flex flex-col gap-1">
					<span class="text-xs text-neutral-500">Status</span>
					<select
						value={status()}
						onChange={(e) => setStatus(e.currentTarget.value)}
						class="rounded border border-neutral-300 px-2 py-1.5"
					>
						<For each={STATUSES}>{(s) => <option value={s}>{s === "" ? "any" : s}</option>}</For>
					</select>
				</label>
				<label class="flex flex-col gap-1">
					<span class="text-xs text-neutral-500">Type</span>
					<select
						value={type()}
						onChange={(e) => setType(e.currentTarget.value)}
						class="rounded border border-neutral-300 px-2 py-1.5"
					>
						<For each={TYPES}>{(t) => <option value={t}>{t === "" ? "any" : t}</option>}</For>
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
				<label class="flex flex-col gap-1">
					<span class="text-xs text-neutral-500">PR / issue #</span>
					<input
						value={pr()}
						onInput={(e) => setPr(e.currentTarget.value)}
						inputmode="numeric"
						placeholder="303"
						class="w-24 rounded border border-neutral-300 px-2 py-1.5"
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
							<th class="px-3 py-2 font-medium">Job</th>
							<th class="px-3 py-2 font-medium">Type</th>
							<th class="px-3 py-2 font-medium">Status</th>
							<th class="px-3 py-2 font-medium">Attempts</th>
							<th class="px-3 py-2 font-medium">Enqueued</th>
							<th class="px-3 py-2 font-medium">Finished</th>
							<th class="px-3 py-2 font-medium">Error</th>
						</tr>
					</thead>
					<tbody>
						<For each={jobs()}>
							{(job) => (
								<tr class="border-b border-neutral-100 last:border-0">
									<td class="px-3 py-2">
										<div class="font-medium">
											{job.owner}/{job.repo}
											<Show when={job.pr}> #{job.pr}</Show>
										</div>
										<div class="max-w-xs truncate text-xs text-neutral-400">{job.job_key}</div>
									</td>
									<td class="px-3 py-2 text-neutral-600">{job.type || "—"}</td>
									<td class="px-3 py-2">
										<span class={`rounded px-1.5 py-0.5 text-xs font-medium ${statusTone(job.status)}`}>
											{job.status}
										</span>
									</td>
									<td class="px-3 py-2 text-neutral-600">{job.attempts}</td>
									<td class="px-3 py-2 whitespace-nowrap text-neutral-600">{timeAgo(job.enqueued_at)}</td>
									<td class="px-3 py-2 whitespace-nowrap text-neutral-600">{timeAgo(job.finished_at)}</td>
									<td class="max-w-xs truncate px-3 py-2 text-xs text-red-700" title={job.error}>
										{job.error || ""}
									</td>
								</tr>
							)}
						</For>
						<Show when={!loading() && jobs().length === 0}>
							<tr>
								<td colspan={7} class="px-3 py-8 text-center text-neutral-400">
									No jobs match the filters.
								</td>
							</tr>
						</Show>
					</tbody>
				</table>
			</div>
		</div>
	);
}
