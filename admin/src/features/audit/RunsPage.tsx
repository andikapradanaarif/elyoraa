import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, Input, Select, Table, type TableColumn } from "@/components";
import { type AgentMessage, type AgentRun, auditApi } from "@/services/api";
import { timeAgo } from "@/services/format";
import { statusChipColor } from "@/features/jobs/JobsPage";
import { durationMS } from "./format";
import { RunTrace } from "./RunTrace";

const SUBJECT_OPTIONS = [
	{ value: "", label: "any subject" },
	{ value: "pr", label: "PR" },
	{ value: "issue", label: "Issue" },
];

const PHASE_OPTIONS = [
	{ value: "", label: "any phase" },
	{ value: "discovery", label: "discovery" },
	{ value: "reconcile", label: "reconcile" },
	{ value: "gate", label: "gate" },
	{ value: "split", label: "split" },
	{ value: "issue", label: "issue" },
	{ value: "respond", label: "respond" },
];

const STATUS_OPTIONS = [
	{ value: "", label: "any status" },
	{ value: "running", label: "running" },
	{ value: "completed", label: "completed" },
	{ value: "failed", label: "failed" },
	{ value: "cancelled", label: "cancelled" },
	{ value: "timeout", label: "timeout" },
];

interface RunRow extends AgentRun {
	key: string;
	inspect?: () => void;
}

const columns: TableColumn<RunRow>[] = [
	{
		label: "Repository",
		class: "min-w-[220px]",
		fnDataIndex: (run) => `${run.owner}/${run.repo}`,
		render: (run) => (
			<div class="min-w-0">
				<div class="font-medium text-ink">
					{run.owner}/{run.repo} <span class="text-ink-3">#{run.subject_number}</span>
				</div>
				<div class="max-w-xs truncate font-mono text-[11px] text-ink-3">{run.job_key}</div>
			</div>
		),
	},
	{
		label: "Phase",
		fnDataIndex: (run) => run.phase,
		render: (run) => (
			<div class="flex flex-wrap items-center gap-1.5">
				<Chip size="sm" color="blue">{run.phase}</Chip>
				<span class="text-xs text-ink-3">{run.job_type} · attempt {run.attempt}</span>
			</div>
		),
	},
	{
		label: "Runner / model",
		class: "min-w-[160px]",
		fnDataIndex: (run) => run.resolved_model || run.requested_model || "",
		render: (run) => (
			<div>
				<div class="text-ink-2">{run.runner}</div>
				<div class="max-w-44 truncate font-mono text-[11px] text-ink-3">
					{run.resolved_model || run.requested_model || "—"}
				</div>
			</div>
		),
	},
	{
		label: "Status",
		fnDataIndex: (run) => run.status,
		render: (run) => <Chip size="sm" color={statusChipColor(run.status)}>{run.status}</Chip>,
	},
	{
		label: "Work",
		fnDataIndex: (run) => run.tool_calls,
		render: (run) => (
			<span class="whitespace-nowrap text-ink-2" title="tool calls / turns / input / output / cached tokens">
				{run.tool_calls} tools · {run.turns} turns · {run.input_tokens}/{run.output_tokens}/{run.cached_tokens} tok
			</span>
		),
	},
	{
		label: "Duration",
		fnDataIndex: (run) => run.duration_ms,
		render: (run) => <span class="whitespace-nowrap text-ink-2">{durationMS(run.duration_ms)}</span>,
	},
	{
		label: "Started",
		fnDataIndex: (run) => run.started_at,
		render: (run) => <span class="whitespace-nowrap text-ink-2">{timeAgo(run.started_at)}</span>,
	},
	{
		label: "Inspect",
		fnDataIndex: (run) => run.id,
		render: (run) => (
			<Button variant="outlined" size="sm" onClick={() => run.inspect?.()}>
				Inspect
			</Button>
		),
	},
];

/** Agent execution metadata plus ordered turn-by-turn traces when present. */
export default function RunsPage() {
	const [runs, setRuns] = createSignal<RunRow[]>([]);
	const [error, setError] = createSignal("");
	const [loading, setLoading] = createSignal(true);
	const [repo, setRepo] = createSignal("");
	const [subjectType, setSubjectType] = createSignal("");
	const [phase, setPhase] = createSignal("");
	const [status, setStatus] = createSignal("");
	const [selected, setSelected] = createSignal<AgentRun | undefined>();
	const [messages, setMessages] = createSignal<AgentMessage[]>([]);
	const [traceLoading, setTraceLoading] = createSignal(false);
	const [traceError, setTraceError] = createSignal("");

	async function load() {
		try {
			const res = await auditApi.listRuns({
				repo: repo().trim(),
				subject_type: subjectType(),
				phase: phase(),
				status: status(),
				limit: "200",
			});
			setRuns(
				res.runs.map((run) => ({
					...run,
					key: String(run.id),
					inspect: () => void inspect(run),
				})),
			);
			setError("");
		} catch {
			setError("failed to load runs");
		} finally {
			setLoading(false);
		}
	}

	async function inspect(run: AgentRun) {
		setTraceLoading(true);
		setTraceError("");
		setSelected(run);
		setMessages([]);
		try {
			const res = await auditApi.getRunMessages(run.id);
			setSelected(res.run);
			setMessages(res.messages);
		} catch {
			setTraceError("failed to load run trace");
		} finally {
			setTraceLoading(false);
		}
	}

	onSettled(() => {
		void load();
	});

	function applyFilters(e: SubmitEvent) {
		e.preventDefault();
		setLoading(true);
		void load();
	}

	return (
		<div class="flex flex-col gap-4">
			<div class="flex items-center justify-between">
				<h1 class="text-lg font-semibold text-ink">Runs</h1>
				<Button variant="outlined" size="sm" onClick={() => void load()}>
					Refresh
				</Button>
			</div>

			<form onSubmit={applyFilters} class="flex flex-wrap items-end gap-3">
				<Input
					label="Repo (owner/repo)"
					value={repo()}
					onInput={(e) => setRepo(e.currentTarget.value)}
					placeholder="andikapradanaarif/borneo"
					wrapperClass="w-56"
				/>
				<Select
					label="Subject"
					options={SUBJECT_OPTIONS}
					value={subjectType()}
					onChange={setSubjectType}
					size="sm"
					wrapperClass="w-36"
				/>
				<Select
					label="Phase"
					options={PHASE_OPTIONS}
					value={phase()}
					onChange={setPhase}
					size="sm"
					wrapperClass="w-40"
				/>
				<Select
					label="Status"
					options={STATUS_OPTIONS}
					value={status()}
					onChange={setStatus}
					size="sm"
					wrapperClass="w-40"
				/>
				<Button type="submit" size="md">
					Apply
				</Button>
			</form>

			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Table
				tableId="runs"
				columns={columns}
				dataSource={runs()}
				isLoading={loading()}
				emptyText="No runs match the filters."
			/>

			<Show when={selected()}>
				{(run) => (
					<section class="flex flex-col gap-3 rounded border border-line bg-paper-card p-4">
						<div class="flex items-center justify-between gap-3">
							<div>
								<h2 class="font-semibold text-ink">
									{run().phase} run #{run().id}
								</h2>
								<div class="mt-1 text-xs text-ink-3">
									{run().owner}/{run().repo} #{run().subject_number} · started {timeAgo(run().started_at)}
								</div>
							</div>
							<Button variant="outlined" size="sm" onClick={() => setSelected(undefined)}>
								Close
							</Button>
						</div>
						<Show when={traceError()}>
							<Alert severity="error">{traceError()}</Alert>
						</Show>
						<RunTrace run={run()} messages={messages()} loading={traceLoading()} />
					</section>
				)}
			</Show>
		</div>
	);
}
