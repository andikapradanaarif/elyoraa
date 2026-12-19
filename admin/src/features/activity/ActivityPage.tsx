import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, Input, Select, Table, type TableColumn } from "@/components";
import { type Activity, activityApi } from "@/services/api";
import { timeAgo } from "@/services/format";
import { statusChipColor } from "@/features/jobs/JobsPage";

const EVENT_TYPE_OPTIONS = [
	{ value: "", label: "any event" },
	{ value: "pull_request", label: "pull_request" },
	{ value: "issue_comment", label: "issue_comment" },
	{ value: "pull_request_review", label: "pull_request_review" },
	{ value: "pull_request_review_comment", label: "pull_request_review_comment" },
	{ value: "issues", label: "issues" },
	{ value: "reaction", label: "reaction" },
];

interface ActivityRow extends Activity {
	key: string;
}

const columns: TableColumn<ActivityRow>[] = [
	{
		label: "When",
		fnDataIndex: (entry) => entry.received_at,
		render: (entry) => <span class="whitespace-nowrap text-ink-2">{timeAgo(entry.received_at)}</span>,
	},
	{
		label: "Event",
		class: "min-w-[180px]",
		fnDataIndex: (entry) => entry.event_type,
		render: (entry) => (
			<span>
				<span class="font-medium text-ink">{entry.event_type}</span>
				<Show when={entry.action}>
					<span class="text-ink-3">/{entry.action}</span>
				</Show>
			</span>
		),
	},
	{
		label: "Repository",
		fnDataIndex: (entry) => `${entry.owner}/${entry.repo}`,
		render: (entry) => (
			<Show when={entry.owner}>
				<span class="text-ink-2">
					{entry.owner}/{entry.repo}
					<Show when={entry.pr_number}> #{entry.pr_number}</Show>
				</span>
			</Show>
		),
	},
	{
		label: "Status",
		fnDataIndex: (entry) => entry.status,
		render: (entry) => (
			<Chip size="sm" color={statusChipColor(entry.status)}>
				{entry.status || "—"}
			</Chip>
		),
	},
	{
		label: "Detail",
		class: "max-w-[320px]",
		fnDataIndex: (entry) => entry.error || "",
		render: (entry) => (
			<span class="block truncate text-xs text-ink-3" title={entry.error}>
				{entry.error || ""}
			</span>
		),
	},
];

/** Webhook activity feed — every event the system received, newest first. */
export default function ActivityPage() {
	const [entries, setEntries] = createSignal<ActivityRow[]>([]);
	const [error, setError] = createSignal("");
	const [loading, setLoading] = createSignal(true);
	const [repo, setRepo] = createSignal("");
	const [type, setType] = createSignal("");

	async function load() {
		try {
			const res = await activityApi.list({ repo: repo().trim(), type: type(), limit: "200" });
			setEntries(res.activities.map((a) => ({ ...a, key: a.delivery_id })));
			setError("");
		} catch {
			setError("failed to load activity");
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
		void load();
	}

	return (
		<div class="flex flex-col gap-4">
			<h1 class="text-lg font-semibold text-ink">Activity</h1>

			<form onSubmit={applyFilters} class="flex flex-wrap items-end gap-3">
				<Select
					label="Event type"
					options={EVENT_TYPE_OPTIONS}
					value={type()}
					onChange={setType}
					size="sm"
					wrapperClass="w-56"
				/>
				<Input
					label="Repo (owner/repo)"
					value={repo()}
					onInput={(e) => setRepo(e.currentTarget.value)}
					placeholder="andikapradanaarif/borneo"
					wrapperClass="w-56"
				/>
				<Button type="submit" size="md">
					Apply
				</Button>
			</form>

			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Table
				tableId="activity"
				columns={columns}
				dataSource={entries()}
				isLoading={loading()}
				emptyText="No activity yet."
			/>
		</div>
	);
}
