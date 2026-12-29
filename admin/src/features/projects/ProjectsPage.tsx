import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, type ChipColor, Input, Table, type TableColumn } from "@/components";
import { ApiError, type Project, type ProjectPatch, projectsApi } from "@/services/api";
import { timeAgo } from "@/services/format";

interface ProjectRow extends Project {
	key: string;
}

type ToggleField = "enabled" | "pr_review_enabled" | "issue_review_enabled";

function cloneState(p: Project): string {
	return p.clone_status ?? p.state ?? "ready";
}

function cloneDetail(p: Project): string {
	return p.clone_error ?? p.error ?? "";
}

function isDBProject(p: Project): boolean {
	return p.clone_status !== undefined;
}

function stateChipColor(state: string): ChipColor {
	switch (state) {
		case "ready":
			return "green";
		case "cloning":
			return "blue";
		case "pending":
			return "yellow";
		default:
			return "red";
	}
}

function errorText(err: unknown, fallback: string): string {
	return err instanceof ApiError && err.body ? err.body : fallback;
}

/**
 * Project registry and per-repository switchboard. In DB mode the server
 * returns full project records; the legacy disk registry shape still renders
 * as a read-only clone list because policy writes require DATABASE_URL.
 */
export default function ProjectsPage() {
	const [projects, setProjects] = createSignal<ProjectRow[]>([]);
	const [explicitRegistry, setExplicitRegistry] = createSignal(false);
	const [slug, setSlug] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);
	const [loading, setLoading] = createSignal(true);
	const [modelDrafts, setModelDrafts] = createSignal<Record<string, string>>({});
	const [pending, setPending] = createSignal<Record<string, boolean>>({});

	function rowKey(p: Project): string {
		return `${p.owner}/${p.repo}`;
	}

	function actionKey(p: Project, action: string): string {
		return `${rowKey(p)}:${action}`;
	}

	function isPending(p: Project, action: string): boolean {
		return pending()[actionKey(p, action)] === true;
	}

	function markPending(key: string, value: boolean) {
		setPending((current) => ({ ...current, [key]: value }));
	}

	async function load() {
		try {
			const res = await projectsApi.list();
			const rows = res.projects.map((p) => ({ ...p, key: rowKey(p) }));
			setProjects(rows);
			setModelDrafts((current) => {
				const present = new Set(rows.map((p) => p.key));
				const next: Record<string, string> = {};
				for (const [key, value] of Object.entries(current)) {
					if (present.has(key)) next[key] = value;
				}
				for (const p of rows) {
					if (!Object.hasOwn(next, p.key)) next[p.key] = p.model_override ?? "";
				}
				return next;
			});
			setExplicitRegistry(res.explicit_registry);
		} catch {
			setError("failed to load projects");
		} finally {
			setLoading(false);
		}
	}

	onSettled(() => {
		void load();
		const timer = setInterval(() => {
			if (projects().some((p) => cloneState(p) === "cloning")) {
				void load();
			}
		}, 5_000);
		return () => clearInterval(timer);
	});

	async function add(e: SubmitEvent) {
		e.preventDefault();
		if (busy()) return;
		setError("");
		setNotice("");
		const parts = slug().trim().split("/");
		if (parts.length !== 2 || !parts[0] || !parts[1]) {
			setError("use owner/repo form");
			return;
		}
		setBusy(true);
		try {
			await projectsApi.add(parts[0], parts[1]);
			setNotice(`cloning ${parts[0]}/${parts[1]} — large repositories can take minutes`);
			setSlug("");
			await load();
		} catch (err) {
			setError(errorText(err, "failed to add project"));
		} finally {
			setBusy(false);
		}
	}

	async function updatePolicy(p: Project, patch: ProjectPatch, action: string): Promise<boolean> {
		const key = actionKey(p, action);
		if (pending()[key]) return false;
		setError("");
		setNotice("");
		markPending(key, true);
		try {
			const updated = await projectsApi.update(p.owner, p.repo, patch);
			if (action === "model") {
				setModelDrafts((current) => ({ ...current, [rowKey(p)]: updated.model_override ?? "" }));
			}
			await load();
			return true;
		} catch (err) {
			setError(errorText(err, "failed to update project"));
			return false;
		} finally {
			markPending(key, false);
		}
	}

	async function toggle(p: Project, field: ToggleField, checked: boolean, input: HTMLInputElement) {
		const ok = await updatePolicy(p, { [field]: checked } as ProjectPatch, field);
		if (!ok) input.checked = !checked;
	}

	function saveModelOverride(p: Project) {
		const key = rowKey(p);
		void updatePolicy(p, { model_override: (modelDrafts()[key] ?? "").trim() }, "model");
	}

	async function retryClone(p: Project) {
		const key = actionKey(p, "retry");
		if (pending()[key]) return;
		setError("");
		setNotice("");
		markPending(key, true);
		try {
			await projectsApi.retryClone(p.owner, p.repo);
			setNotice(`retrying clone for ${p.owner}/${p.repo}`);
			await load();
		} catch (err) {
			setError(errorText(err, "failed to retry clone"));
		} finally {
			markPending(key, false);
		}
	}

	async function remove(p: Project) {
		if (
			!window.confirm(
				`Remove ${p.owner}/${p.repo}? The bare clone is deleted; audit history is preserved.`,
			)
		) {
			return;
		}
		const key = actionKey(p, "remove");
		if (pending()[key]) return;
		setError("");
		markPending(key, true);
		try {
			await projectsApi.remove(p.owner, p.repo);
			await load();
		} catch (err) {
			setError(errorText(err, "failed to remove project"));
		} finally {
			markPending(key, false);
		}
	}

	function policyToggle(p: ProjectRow, field: ToggleField, label: string, checked: boolean) {
		return (
			<label class="flex items-center gap-1.5 whitespace-nowrap text-xs text-ink-2">
				<input
					type="checkbox"
					class="h-3.5 w-3.5 accent-primary-500"
					checked={checked}
					disabled={!isDBProject(p) || isPending(p, field)}
					onChange={(e) => void toggle(p, field, e.currentTarget.checked, e.currentTarget)}
					aria-label={`${label} for ${p.owner}/${p.repo}`}
				/>
				<span>{label}</span>
			</label>
		);
	}

	const columns: TableColumn<ProjectRow>[] = [
		{
			label: "Repository",
			class: "min-w-[230px]",
			fnDataIndex: (p) => rowKey(p),
			render: (p) => (
				<div class="min-w-0">
					<div class="font-medium text-ink">
						{p.owner}/{p.repo}
					</div>
					<Show when={isDBProject(p)}>
						<div class="mt-0.5 text-[11px] text-ink-3">
							branch {p.default_branch || "—"} · activity {timeAgo(p.last_activity_at)}
						</div>
					</Show>
				</div>
			),
		},
		{
			label: "Clone status",
			class: "min-w-[130px]",
			fnDataIndex: (p) => cloneState(p),
			render: (p) => (
				<div class="flex max-w-[280px] flex-col gap-1">
					<div>
						<Chip size="sm" color={stateChipColor(cloneState(p))}>
							{cloneState(p)}
						</Chip>
					</div>
					<Show when={cloneDetail(p)}>
						<span class="block truncate text-xs text-danger-600" title={cloneDetail(p)}>
							{cloneDetail(p)}
						</span>
					</Show>
				</div>
			),
		},
		{
			label: "Reviews",
			class: "min-w-[150px]",
			fnDataIndex: (p) => p.enabled ?? true,
			render: (p) => (
				<div class="flex flex-col gap-1.5">
					{policyToggle(p, "enabled", "Enabled", p.enabled ?? true)}
					{policyToggle(p, "pr_review_enabled", "PR reviews", p.pr_review_enabled ?? true)}
					{policyToggle(p, "issue_review_enabled", "Issue reviews", p.issue_review_enabled ?? true)}
				</div>
			),
		},
		{
			label: "Model override",
			class: "min-w-[230px]",
			fnDataIndex: (p) => p.model_override ?? "",
			render: (p) => (
				<Show when={isDBProject(p)} fallback={<span class="text-ink-3">—</span>}>
					<div class="flex items-start gap-2">
						<Input
							ariaLabel={`Model override for ${p.owner}/${p.repo}`}
							value={modelDrafts()[rowKey(p)] ?? p.model_override ?? ""}
							onInput={(e) =>
								setModelDrafts((current) => ({ ...current, [rowKey(p)]: e.currentTarget.value }))
							}
							placeholder="server default"
							wrapperClass="w-44"
							class="h-8 text-xs"
						/>
						<Button
							variant="outlined"
							size="sm"
							disabled={
								isPending(p, "model") ||
								(modelDrafts()[rowKey(p)] ?? "").trim() === (p.model_override ?? "")
							}
							isLoading={isPending(p, "model")}
							onClick={() => saveModelOverride(p)}
						>
							Save
						</Button>
					</div>
					<div class="mt-1 text-[11px] text-ink-3">empty uses the server default</div>
				</Show>
			),
		},
		{
			label: "",
			class: "text-right min-w-[150px]",
			fnDataIndex: () => "",
			render: (p) => (
				<Show when={!explicitRegistry()}>
					<div class="flex justify-end gap-2">
						<Show when={isDBProject(p) && (cloneState(p) === "failed" || cloneState(p) === "pending")}>
							<Button
								variant="outlined"
								size="sm"
								isLoading={isPending(p, "retry")}
								onClick={() => void retryClone(p)}
							>
								Retry clone
							</Button>
						</Show>
						<Show when={cloneState(p) !== "cloning"}>
							<Button
								variant="outlined"
								color="danger"
								size="sm"
								isLoading={isPending(p, "remove")}
								onClick={() => void remove(p)}
							>
								Remove
							</Button>
						</Show>
					</div>
				</Show>
			),
		},
	];

	return (
		<div class="flex flex-col gap-4">
			<h1 class="text-lg font-semibold text-ink">Projects</h1>

			<Show when={explicitRegistry()}>
				<Alert severity="warning">
					REGISTERED_REPOS is set on the server — the registry is managed in the environment; adding projects
					here is disabled.
				</Alert>
			</Show>
			<Show when={notice()}>
				<Alert severity="info">{notice()}</Alert>
			</Show>
			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Show when={!explicitRegistry()}>
				<form onSubmit={add} class="flex items-end gap-3">
					<Input
						label="Add repository (owner/repo)"
						value={slug()}
						onInput={(e) => setSlug(e.currentTarget.value)}
						placeholder="andikapradanaarif/borneo"
						wrapperClass="w-80"
					/>
					<Button type="submit" isLoading={busy()}>
						Add project
					</Button>
				</form>
			</Show>

			<Table
				tableId="projects"
				columns={columns}
				dataSource={projects()}
				isLoading={loading()}
				emptyText="No projects registered yet."
			/>
		</div>
	);
}
