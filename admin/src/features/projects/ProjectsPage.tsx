import { createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, type Project, projectsApi } from "@/services/api";

/**
 * Registered repositories. Adding one triggers a background bare clone on
 * the server — the clone itself is the registration — so the page polls
 * while any project is in the cloning state.
 */
export default function ProjectsPage() {
	const [projects, setProjects] = createSignal<Project[]>([]);
	const [explicitRegistry, setExplicitRegistry] = createSignal(false);
	const [slug, setSlug] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);

	async function load() {
		try {
			const res = await projectsApi.list();
			setProjects(res.projects);
			setExplicitRegistry(res.explicit_registry);
		} catch {
			setError("failed to load projects");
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

	return (
		<div>
			<h1 class="mb-4 text-lg font-semibold">Projects</h1>

			<Show when={explicitRegistry()}>
				<p class="mb-3 rounded border border-amber-200 bg-amber-50 px-3 py-2 text-sm text-amber-800">
					REGISTERED_REPOS is set on the server — the registry is managed in the environment; adding projects
					here is disabled.
				</p>
			</Show>
			<Show when={notice()}>
				<p class="mb-3 rounded border border-blue-200 bg-blue-50 px-3 py-2 text-sm text-blue-800">{notice()}</p>
			</Show>
			<Show when={error()}>
				<p class="mb-3 rounded border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-800">{error()}</p>
			</Show>

			<Show when={!explicitRegistry()}>
				<form onSubmit={add} class="mb-4 flex items-end gap-2 text-sm">
					<label class="flex flex-col gap-1">
						<span class="text-xs text-neutral-500">Add repository (owner/repo)</span>
						<input
							value={slug()}
							onInput={(e) => setSlug(e.currentTarget.value)}
							placeholder="andikapradanaarif/borneo"
							class="w-72 rounded border border-neutral-300 px-2 py-1.5"
						/>
					</label>
					<button
						type="submit"
						disabled={busy()}
						class="rounded bg-neutral-900 px-3 py-1.5 text-white hover:bg-neutral-700 disabled:opacity-50"
					>
						{busy() ? "Adding…" : "Add project"}
					</button>
				</form>
			</Show>

			<div class="overflow-x-auto rounded-lg border border-neutral-200 bg-white">
				<table class="w-full text-sm">
					<thead>
						<tr class="border-b border-neutral-200 text-left text-xs text-neutral-500">
							<th class="px-3 py-2 font-medium">Repository</th>
							<th class="px-3 py-2 font-medium">State</th>
							<th class="px-3 py-2 font-medium">Detail</th>
							<th class="px-3 py-2 font-medium" />
						</tr>
					</thead>
					<tbody>
						<For each={projects()}>
							{(p) => (
								<tr class="border-b border-neutral-100 last:border-0">
									<td class="px-3 py-2 font-medium">
										{p.owner}/{p.repo}
									</td>
									<td class="px-3 py-2">
										<span
											class={`rounded px-1.5 py-0.5 text-xs font-medium ${
												p.state === "ready"
													? "bg-emerald-100 text-emerald-800"
													: p.state === "cloning"
														? "bg-blue-100 text-blue-800"
														: "bg-red-100 text-red-800"
											}`}
										>
											{p.state}
										</span>
									</td>
									<td class="max-w-md truncate px-3 py-2 text-xs text-neutral-500" title={p.error}>
										{p.error || ""}
									</td>
									<td class="px-3 py-2 text-right">
										<Show when={!explicitRegistry() && p.state !== "cloning"}>
											<button
												type="button"
												onClick={() => void remove(p)}
												class="rounded border border-red-300 px-2 py-1 text-xs text-red-700 hover:bg-red-50"
											>
												Remove
											</button>
										</Show>
									</td>
								</tr>
							)}
						</For>
						<Show when={projects().length === 0}>
							<tr>
								<td colspan={4} class="px-3 py-8 text-center text-neutral-400">
									No projects registered yet.
								</td>
							</tr>
						</Show>
					</tbody>
				</table>
			</div>
		</div>
	);
}
