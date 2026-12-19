import { createSignal, For, onSettled, Show } from "solid-js";
import { ApiError, membersApi } from "@/services/api";
import { getMember, type Member } from "@/services/session";
import { timeAgo } from "@/services/format";

/** Member management — invites and removals are master-admin only. */
export default function MembersPage() {
	const [members, setMembers] = createSignal<Member[]>([]);
	const [email, setEmail] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);

	const isMaster = () => getMember()?.role === "admin";

	async function load() {
		try {
			const res = await membersApi.list();
			setMembers(res.members);
		} catch {
			setError("failed to load members");
		}
	}

	onSettled(() => {
		void load();
	});

	async function invite(e: SubmitEvent) {
		e.preventDefault();
		if (busy()) return;
		setError("");
		setNotice("");
		setBusy(true);
		try {
			await membersApi.invite(email().trim());
			setNotice(`${email().trim()} invited — they set their PIN on first sign-in.`);
			setEmail("");
			await load();
		} catch (err) {
			setError(err instanceof ApiError && err.body ? err.body : "invite failed");
		} finally {
			setBusy(false);
		}
	}

	async function remove(m: Member) {
		if (!window.confirm(`Remove ${m.email}? Their sessions are revoked immediately.`)) {
			return;
		}
		setError("");
		try {
			await membersApi.remove(m.id);
			await load();
		} catch (err) {
			setError(err instanceof ApiError && err.body ? err.body : "remove failed");
		}
	}

	return (
		<div>
			<h1 class="mb-4 text-lg font-semibold">Members</h1>

			<Show when={notice()}>
				<p class="mb-3 rounded border border-blue-200 bg-blue-50 px-3 py-2 text-sm text-blue-800">{notice()}</p>
			</Show>
			<Show when={error()}>
				<p class="mb-3 rounded border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-800">{error()}</p>
			</Show>

			<Show when={isMaster()}>
				<form onSubmit={invite} class="mb-4 flex items-end gap-2 text-sm">
					<label class="flex flex-col gap-1">
						<span class="text-xs text-neutral-500">Invite by email</span>
						<input
							type="email"
							required
							value={email()}
							onInput={(e) => setEmail(e.currentTarget.value)}
							placeholder="teammate@example.com"
							class="w-72 rounded border border-neutral-300 px-2 py-1.5"
						/>
					</label>
					<button
						type="submit"
						disabled={busy()}
						class="rounded bg-neutral-900 px-3 py-1.5 text-white hover:bg-neutral-700 disabled:opacity-50"
					>
						{busy() ? "Inviting…" : "Invite"}
					</button>
				</form>
			</Show>

			<div class="overflow-x-auto rounded-lg border border-neutral-200 bg-white">
				<table class="w-full text-sm">
					<thead>
						<tr class="border-b border-neutral-200 text-left text-xs text-neutral-500">
							<th class="px-3 py-2 font-medium">Email</th>
							<th class="px-3 py-2 font-medium">Role</th>
							<th class="px-3 py-2 font-medium">PIN</th>
							<th class="px-3 py-2 font-medium">Invited by</th>
							<th class="px-3 py-2 font-medium">Joined</th>
							<th class="px-3 py-2 font-medium" />
						</tr>
					</thead>
					<tbody>
						<For each={members()}>
							{(m) => (
								<tr class="border-b border-neutral-100 last:border-0">
									<td class="px-3 py-2 font-medium">{m.email}</td>
									<td class="px-3 py-2">
										<span
											class={`rounded px-1.5 py-0.5 text-xs font-medium ${
												m.role === "admin" ? "bg-purple-100 text-purple-800" : "bg-neutral-100 text-neutral-700"
											}`}
										>
											{m.role}
										</span>
									</td>
									<td class="px-3 py-2 text-neutral-600">{m.pin_set ? "set" : "not set yet"}</td>
									<td class="px-3 py-2 text-neutral-600">{m.invited_by || "—"}</td>
									<td class="px-3 py-2 text-neutral-600">{timeAgo(m.created_at)}</td>
									<td class="px-3 py-2 text-right">
										<Show when={isMaster() && m.role !== "admin" && m.id !== getMember()?.id}>
											<button
												type="button"
												onClick={() => void remove(m)}
												class="rounded border border-red-300 px-2 py-1 text-xs text-red-700 hover:bg-red-50"
											>
												Remove
											</button>
										</Show>
									</td>
								</tr>
							)}
						</For>
					</tbody>
				</table>
			</div>
		</div>
	);
}
