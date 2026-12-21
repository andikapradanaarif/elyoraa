import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Chip, Input, Table, type TableColumn } from "@/components";
import { ApiError, membersApi } from "@/services/api";
import { getMember, type Member } from "@/services/session";
import { timeAgo } from "@/services/format";

interface MemberRow extends Member {
	key: number;
}

/** Member management — invites and removals are master-admin only. */
export default function MembersPage() {
	const [members, setMembers] = createSignal<MemberRow[]>([]);
	const [email, setEmail] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [setupToken, setSetupToken] = createSignal("");
	const [setupEmail, setSetupEmail] = createSignal("");
	const [busy, setBusy] = createSignal(false);
	const [loading, setLoading] = createSignal(true);

	const isMaster = () => getMember()?.role === "admin";

	async function load() {
		try {
			const res = await membersApi.list();
			setMembers(res.members.map((m) => ({ ...m, key: m.id })));
		} catch {
			setError("failed to load members");
		} finally {
			setLoading(false);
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
			const invited = email().trim();
			const res = await membersApi.invite(invited);
			setSetupEmail(res.member.email);
			setSetupToken(res.setup_token);
			setNotice("");
			setEmail("");
			await load();
		} catch (err) {
			setError(err instanceof ApiError && err.body ? err.body : "invite failed");
		} finally {
			setBusy(false);
		}
	}

	async function copySetupToken() {
		try {
			await navigator.clipboard.writeText(setupToken());
			setNotice("Setup token copied.");
		} catch {
			setError("Copy failed — select and copy the token manually.");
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

	const columns: TableColumn<MemberRow>[] = [
		{
			label: "Email",
			class: "min-w-[220px]",
			fnDataIndex: (m) => m.email,
			render: (m) => <span class="font-medium text-ink">{m.email}</span>,
		},
		{
			label: "Role",
			fnDataIndex: (m) => m.role,
			render: (m) => (
				<Chip size="sm" color={m.role === "admin" ? "indigo" : "grey"}>
					{m.role}
				</Chip>
			),
		},
		{
			label: "PIN",
			fnDataIndex: (m) => (m.pin_set ? "set" : "pending"),
			render: (m) => (
				<span class={m.pin_set ? "text-ink-2" : "text-warning-600"}>{m.pin_set ? "set" : "not set yet"}</span>
			),
		},
		{
			label: "Invited by",
			fnDataIndex: (m) => m.invited_by || "",
			render: (m) => <span class="text-ink-2">{m.invited_by || "—"}</span>,
		},
		{
			label: "Joined",
			fnDataIndex: (m) => m.created_at,
			render: (m) => <span class="whitespace-nowrap text-ink-2">{timeAgo(m.created_at)}</span>,
		},
		{
			label: "",
			class: "text-right",
			fnDataIndex: () => "",
			render: (m) => (
				<Show when={isMaster() && m.role !== "admin" && m.id !== getMember()?.id}>
					<Button variant="outlined" color="danger" size="sm" onClick={() => void remove(m)}>
						Remove
					</Button>
				</Show>
			),
		},
	];

	return (
		<div class="flex flex-col gap-4">
			<h1 class="text-lg font-semibold text-ink">Members</h1>

			<Show when={setupToken()}>
				<Alert severity="warning" onClose={() => setSetupToken("")}>
					<div class="flex flex-col gap-2">
						<div>
							<span class="font-medium">One-time setup token for {setupEmail()}.</span> Share it through a
							trusted channel — it is shown only now and expires in 24 hours.
						</div>
						<div class="flex flex-wrap items-center gap-2">
							<code class="max-w-full overflow-x-auto rounded-[2px] border border-warning-300 bg-white/70 px-2 py-1 font-mono text-xs select-all">
								{setupToken()}
							</code>
							<Button variant="outlined" size="sm" onClick={() => void copySetupToken()}>
								Copy
							</Button>
						</div>
					</div>
				</Alert>
			</Show>
			<Show when={notice()}>
				<Alert severity="info">{notice()}</Alert>
			</Show>
			<Show when={error()}>
				<Alert severity="error">{error()}</Alert>
			</Show>

			<Show when={isMaster()}>
				<form onSubmit={invite} class="flex items-end gap-3">
					<Input
						label="Invite by email"
						type="email"
						required
						value={email()}
						onInput={(e) => setEmail(e.currentTarget.value)}
						placeholder="teammate@example.com"
						wrapperClass="w-80"
					/>
					<Button type="submit" isLoading={busy()}>
						Invite
					</Button>
				</form>
			</Show>

			<Table
				tableId="members"
				columns={columns}
				dataSource={members()}
				isLoading={loading()}
				emptyText="No members yet."
			/>
		</div>
	);
}
