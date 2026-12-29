import { createSignal, For, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, Input, Select, Table, type TableColumn } from "@/components";
import { type AgentMessage, type AgentRun, type Publication, auditApi } from "@/services/api";
import { timeAgo } from "@/services/format";
import { statusChipColor } from "@/features/jobs/JobsPage";
import { durationMS } from "./format";
import { RunTrace } from "./RunTrace";

const SUBJECT_OPTIONS = [
	{ value: "", label: "any subject" },
	{ value: "pr", label: "PR" },
	{ value: "issue", label: "Issue" },
];

const VERDICT_OPTIONS = [
	{ value: "", label: "any verdict" },
	{ value: "approve", label: "approve" },
	{ value: "request_changes", label: "request_changes" },
	{ value: "comment", label: "comment" },
	{ value: "split_suggested", label: "split_suggested" },
];

function verdictColor(verdict: string | undefined): "green" | "red" | "blue" | "orange" | "grey" {
	switch (verdict) {
		case "approve":
			return "green";
		case "request_changes":
			return "red";
		case "split_suggested":
			return "orange";
		case "comment":
			return "blue";
		default:
			return "grey";
	}
}

const columns: TableColumn<PublicationRow>[] = [
	{
		label: "Repository",
		class: "min-w-[240px]",
		fnDataIndex: (pub) => `${pub.owner}/${pub.repo}`,
		render: (pub) => (
			<div class="min-w-0">
				<div class="font-medium text-ink">
					{pub.owner}/{pub.repo} <span class="text-ink-3">#{pub.subject_number}</span>
				</div>
				<div class="max-w-xs truncate text-xs text-ink-3" title={pub.subject_title}>
					{pub.subject_title || "—"}
				</div>
			</div>
		),
	},
	{
		label: "Verdict",
		fnDataIndex: (pub) => pub.verdict || "",
		render: (pub) => (
			<div class="flex flex-wrap items-center gap-1.5">
				<Chip size="sm" color={verdictColor(pub.verdict)}>{pub.verdict || pub.job_type}</Chip>
				<Show when={pub.evidence_complete !== null && pub.evidence_complete !== undefined}>
					<Chip size="sm" color={pub.evidence_complete ? "green" : "yellow"}>
						{pub.evidence_complete ? "evidence complete" : "evidence incomplete"}
					</Chip>
				</Show>
			</div>
		),
	},
	{
		label: "Findings",
		fnDataIndex: (pub) => pub.findings_count,
		render: (pub) => (
			<span class="text-ink-2">
				{pub.findings_count} ({pub.blocking_count} blocking)
				<Show when={pub.created_issues?.length}>
					<span class="text-ink-3"> · {pub.created_issues?.length} issue(s)</span>
				</Show>
			</span>
		),
	},
	{
		label: "Published",
		fnDataIndex: (pub) => pub.published_at,
		render: (pub) => <span class="whitespace-nowrap text-ink-2">{timeAgo(pub.published_at)}</span>,
	},
	{
		label: "GitHub",
		fnDataIndex: (pub) => pub.github_id,
		render: (pub) => (
			<Show when={pub.github_url} fallback={<span class="text-ink-3">—</span>}>
				{(url) => (
					<a class="text-info-600 hover:underline" href={url()} target="_blank" rel="noreferrer">
						{pub.github_kind}
					</a>
				)}
			</Show>
		),
	},
	{
		label: "Inspect",
		fnDataIndex: (pub) => pub.id,
		render: (pub) => (
			<Button variant="outlined" size="sm" onClick={() => pub.inspect?.()}>
				Inspect
			</Button>
		),
	},
];

interface PublicationRow extends Publication {
	key: string;
	inspect?: () => void;
}

/** Immutable GitHub publication audit records with linked execution runs. */
export default function PublicationsPage() {
	const [publications, setPublications] = createSignal<PublicationRow[]>([]);
	const [error, setError] = createSignal("");
	const [loading, setLoading] = createSignal(true);
	const [repo, setRepo] = createSignal("");
	const [subjectType, setSubjectType] = createSignal("");
	const [verdict, setVerdict] = createSignal("");
	const [selected, setSelected] = createSignal<Publication | null>(null);
	const [linkedRuns, setLinkedRuns] = createSignal<AgentRun[]>([]);
	const [detailError, setDetailError] = createSignal("");
	const [traceRun, setTraceRun] = createSignal<AgentRun | undefined>();
	const [traceMessages, setTraceMessages] = createSignal<AgentMessage[]>([]);
	const [traceLoading, setTraceLoading] = createSignal(false);

	async function load() {
		try {
			const res = await auditApi.listPublications({
				repo: repo().trim(),
				subject_type: subjectType(),
				verdict: verdict(),
				limit: "200",
			});
			setPublications(
				res.publications.map((pub) => ({
					...pub,
					key: String(pub.id),
					inspect: () => void inspect(pub),
				})),
			);
			setError("");
		} catch {
			setError("failed to load publications");
		} finally {
			setLoading(false);
		}
	}

	async function inspect(pub: Publication) {
		setDetailError("");
		setTraceRun(undefined);
		setTraceMessages([]);
		try {
			const res = await auditApi.getPublication(pub.id);
			setSelected(res.publication);
			setLinkedRuns(res.runs);
		} catch {
			setSelected(pub);
			setLinkedRuns([]);
			setDetailError("failed to load publication detail");
		}
	}

	async function inspectRun(run: AgentRun) {
		setDetailError("");
		setTraceMessages([]);
		setTraceLoading(true);
		setTraceRun(run);
		try {
			const res = await auditApi.getRunMessages(run.id);
			setTraceRun(res.run);
			setTraceMessages(res.messages);
		} catch {
			setTraceMessages([]);
			setDetailError("failed to load run trace");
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
				<h1 class="text-lg font-semibold text-ink">Publications</h1>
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
					label="Verdict"
					options={VERDICT_OPTIONS}
					value={verdict()}
					onChange={setVerdict}
					size="sm"
					wrapperClass="w-48"
				/>
				<Button type="submit" size="md">
					Apply
				</Button>
			</form>

			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Table
				tableId="publications"
				columns={columns}
				dataSource={publications()}
				isLoading={loading()}
				emptyText="No publications match the filters."
			/>

			<Show when={selected()}>
				{(pub) => (
					<section class="flex flex-col gap-4 rounded border border-line bg-paper-card p-4">
						<div class="flex flex-wrap items-center justify-between gap-3">
							<div>
								<h2 class="font-semibold text-ink">
									{pub().owner}/{pub().repo} #{pub().subject_number} publication
								</h2>
								<div class="mt-1 flex flex-wrap gap-2 text-xs text-ink-3">
									<span>{pub().job_type}</span>
									<span>{timeAgo(pub().published_at)}</span>
									<span>{pub().github_kind} {pub().github_id}</span>
								</div>
							</div>
							<Button variant="outlined" size="sm" onClick={() => setSelected(null)}>
								Close
							</Button>
						</div>
						<Show when={detailError()}>
							<Alert severity="error">{detailError()}</Alert>
						</Show>

						<div>
							<h3 class="mb-2 font-mono text-[11px] uppercase tracking-[0.1em] text-ink-2">Published body</h3>
							<pre class="max-h-80 overflow-auto whitespace-pre-wrap break-words rounded bg-paper-subtle p-3 text-sm text-ink">
								{pub().body}
							</pre>
						</div>

						<Show when={pub().findings?.length}>
							<div>
								<h3 class="mb-2 font-mono text-[11px] uppercase tracking-[0.1em] text-ink-2">Findings</h3>
								<div class="flex flex-col gap-2">
									<For each={pub().findings ?? []}>
										{(finding) => (
											<div class="rounded border border-line p-3 text-sm">
												<div class="mb-1 flex flex-wrap items-center gap-2">
													<Chip size="sm" color={finding.severity === "high" ? "red" : finding.severity === "medium" ? "orange" : "blue"}>
														{finding.severity}
													</Chip>
													<span class="font-mono text-xs text-ink-2">{finding.path}:{finding.line}</span>
												</div>
												<div class="whitespace-pre-wrap text-ink">{finding.body}</div>
											</div>
										)}
									</For>
								</div>
							</div>
						</Show>

						<Show when={pub().created_issues?.length}>
							<div>
								<h3 class="mb-2 font-mono text-[11px] uppercase tracking-[0.1em] text-ink-2">Created issues</h3>
								<ul class="flex flex-col gap-1 text-sm">
									<For each={pub().created_issues ?? []}>
										{(issue) => (
											<li>
												<a class="text-info-600 hover:underline" href={issue.url} target="_blank" rel="noreferrer">
													#{issue.number} {issue.title}
												</a>
											</li>
										)}
									</For>
								</ul>
							</div>
						</Show>

						<div>
							<h3 class="mb-2 font-mono text-[11px] uppercase tracking-[0.1em] text-ink-2">Linked runs</h3>
							<Show when={linkedRuns().length > 0} fallback={<div class="text-sm text-ink-3">No linked runs recorded.</div>}>
								<div class="flex flex-col gap-2">
									<For each={linkedRuns()}>
										{(run) => (
											<div class="flex flex-wrap items-center gap-2 rounded border border-line p-2 text-sm">
												<Chip size="sm" color="blue">{run.phase}</Chip>
												<Chip size="sm" color={statusChipColor(run.status)}>{run.status}</Chip>
												<span class="text-ink-2">attempt {run.attempt}</span>
												<span class="text-ink-2">{run.resolved_model || run.requested_model || "model unavailable"}</span>
												<span class="text-ink-3">{durationMS(run.duration_ms)}</span>
												<Button variant="outlined" size="sm" onClick={() => void inspectRun(run)}>
													Trace
												</Button>
											</div>
										)}
									</For>
								</div>
							</Show>
						</div>

						<Show when={traceRun()}>
							<div class="border-t border-line pt-3">
								<h3 class="mb-2 font-mono text-[11px] uppercase tracking-[0.1em] text-ink-2">Run trace</h3>
								<RunTrace run={traceRun()} messages={traceMessages()} loading={traceLoading()} />
							</div>
						</Show>
					</section>
				)}
			</Show>
		</div>
	);
}
