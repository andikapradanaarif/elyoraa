import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, type ChipColor, Input, Select, Table, type TableColumn } from "@/components";
import { type Job, jobsApi } from "@/services/api";
import { timeAgo } from "@/services/format";

const STATUS_OPTIONS = [
	{ value: "", label: "any status" },
	{ value: "queued", label: "queued" },
	{ value: "processing", label: "processing" },
	{ value: "completed", label: "completed" },
	{ value: "failed", label: "failed" },
	{ value: "cancelled", label: "cancelled" },
];

const TYPE_OPTIONS = [
	{ value: "", label: "any type" },
	{ value: "review", label: "review" },
	{ value: "split", label: "split" },
	{ value: "gate", label: "gate" },
	{ value: "issue", label: "issue" },
	{ value: "respond", label: "respond" },
];

export function statusChipColor(status: string): ChipColor {
	switch (status) {
		case "completed":
			return "green";
		case "failed":
			return "red";
		case "processing":
			return "blue";
		case "queued":
			return "yellow";
		default:
			return "grey";
	}
}

interface JobRow extends Job {
	key: string;
}

const columns: TableColumn<JobRow>[] = [
	{
		label: "Job",
		class: "min-w-[220px]",
		fnDataIndex: (job) => `${job.owner}/${job.repo}`,
		render: (job) => (
			<div class="min-w-0">
				<div class="font-medium text-ink">
					{job.owner}/{job.repo}
					<Show when={job.pr}> #{job.pr}</Show>
				</div>
				<div class="max-w-xs truncate font-mono text-[11px] text-ink-3">{job.job_key}</div>
			</div>
		),
	},
	{
		label: "Type",
		fnDataIndex: (job) => job.type || "",
		render: (job) => <span class="text-ink-2">{job.type || "—"}</span>,
	},
	{
		label: "Status",
		fnDataIndex: (job) => job.status,
		render: (job) => (
			<Chip size="sm" color={statusChipColor(job.status)}>
				{job.status}
			</Chip>
		),
	},
	{
		label: "Attempts",
		fnDataIndex: (job) => job.attempts,
		render: (job) => <span class="text-ink-2">{job.attempts}</span>,
	},
	{
		label: "Enqueued",
		fnDataIndex: (job) => job.enqueued_at,
		render: (job) => <span class="whitespace-nowrap text-ink-2">{timeAgo(job.enqueued_at)}</span>,
	},
	{
		label: "Finished",
		fnDataIndex: (job) => job.finished_at ?? "",
		render: (job) => <span class="whitespace-nowrap text-ink-2">{timeAgo(job.finished_at)}</span>,
	},
	{
		label: "Error",
		class: "max-w-[280px]",
		fnDataIndex: (job) => job.error || "",
		render: (job) => (
			<span class="block truncate text-xs text-danger-600" title={job.error}>
				{job.error || ""}
			</span>
		),
	},
];

/** Jobs table with server-side filters and a 15s polling refresh. */
export default function JobsPage() {
	const [jobs, setJobs] = createSignal<JobRow[]>([]);
	const [error, setError] = createSignal("");
	const [loading, setLoading] = createSignal(true);
	const [status, setStatus] = createSignal("");
	const [type, setType] = createSignal("");
	const [repo, setRepo] = createSignal("");
	const [pr, setPr] = createSignal("");

	async function load() {
		try {
			const res = await jobsApi.list({ status: status(), type: type(), repo: repo().trim(), pr: pr().trim() });
			setJobs(res.jobs.map((j) => ({ ...j, key: `${j.job_key}/${j.delivery_id}` })));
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
		<div class="flex flex-col gap-4">
			<div class="flex items-center justify-between">
				<h1 class="text-lg font-semibold text-ink">Jobs</h1>
				<Button variant="outlined" size="sm" onClick={() => void load()}>
					Refresh
				</Button>
			</div>

			<form onSubmit={applyFilters} class="flex flex-wrap items-end gap-3">
				<Select
					label="Status"
					options={STATUS_OPTIONS}
					value={status()}
					onChange={setStatus}
					size="sm"
					wrapperClass="w-40"
				/>
				<Select
					label="Type"
					options={TYPE_OPTIONS}
					value={type()}
					onChange={setType}
					size="sm"
					wrapperClass="w-36"
				/>
				<Input
					label="Repo (owner/repo)"
					value={repo()}
					onInput={(e) => setRepo(e.currentTarget.value)}
					placeholder="andikapradanaarif/borneo"
					wrapperClass="w-56"
				/>
				<Input
					label="PR / issue #"
					value={pr()}
					onInput={(e) => setPr(e.currentTarget.value)}
					inputMode="numeric"
					placeholder="303"
					wrapperClass="w-28"
				/>
				<Button type="submit" size="md">
					Apply
				</Button>
			</form>

			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Table
				tableId="jobs"
				columns={columns}
				dataSource={jobs()}
				isLoading={loading()}
				emptyText="No jobs match the filters."
			/>
		</div>
	);
}
