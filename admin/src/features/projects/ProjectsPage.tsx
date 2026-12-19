import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, type ChipColor, Input, Table, type TableColumn } from "@/components";
import { ApiError, type Project, projectsApi } from "@/services/api";

interface ProjectRow extends Project {
	key: string;
}

function stateChipColor(state: Project["state"]): ChipColor {
	switch (state) {
		case "ready":
			return "green";
		case "cloning":
			return "blue";
		default:
			return "red";
	}
}

/**
 * Registered repositories. Adding one triggers a background bare clone on
 * the server — the clone itself is the registration — so the page polls
 * while any project is in the cloning state.
 */
export default function ProjectsPage() {
	const [projects, setProjects] = createSignal<ProjectRow[]>([]);
	const [explicitRegistry, setExplicitRegistry] = createSignal(false);
	const [slug, setSlug] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);
	const [loading, setLoading] = createSignal(true);

	async function load() {
		try {
			const res = await projectsApi.list();
			setProjects(res.projects.map((p) => ({ ...p, key: `${p.owner}/${p.repo}` })));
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
			if (projects().some((p) => p.state === "cloning")) {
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
			setError(err instanceof ApiError && err.body ? err.body : "failed to add project");
		} finally {
			setBusy(false);
		}
	}

	async function remove(p: Project) {
		if (!window.confirm(`Remove ${p.owner}/${p.repo}? The bare clone is deleted and elyoraa stops serving it.`)) {
			return;
		}
		setError("");
		try {
			await projectsApi.remove(p.owner, p.repo);
			await load();
		} catch (err) {
			setError(err instanceof ApiError && err.body ? err.body : "failed to remove project");
		}
	}

	const columns: TableColumn<ProjectRow>[] = [
		{
			label: "Repository",
			class: "min-w-[240px]",
			fnDataIndex: (p) => `${p.owner}/${p.repo}`,
			render: (p) => (
				<span class="font-medium text-ink">
					{p.owner}/{p.repo}
				</span>
			),
		},
		{
			label: "State",
			fnDataIndex: (p) => p.state,
			render: (p) => (
				<Chip size="sm" color={stateChipColor(p.state)}>
					{p.state}
				</Chip>
			),
		},
		{
			label: "Detail",
			class: "max-w-[360px]",
			fnDataIndex: (p) => p.error ?? "",
			render: (p) => (
				<span class="block truncate text-xs text-ink-3" title={p.error}>
					{p.error || ""}
				</span>
			),
		},
		{
			label: "",
			class: "text-right",
			fnDataIndex: () => "",
			render: (p) => (
				<Show when={!explicitRegistry() && p.state !== "cloning"}>
					<Button variant="outlined" color="danger" size="sm" onClick={() => void remove(p)}>
						Remove
					</Button>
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
