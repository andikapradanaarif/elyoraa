import { useLocation, useNavigate } from "@solidjs/router";
import type { ParentProps } from "solid-js";
import { For, onCleanup, onSettled, Show } from "solid-js";
import { Button } from "@/components";
import { authApi, onAuthExpired } from "@/services/api";
import { clearSession, getMember, getToken, hasSession, setSession } from "@/services/session";

const NAV = [
	{ href: "/jobs", label: "Jobs" },
	{ href: "/projects", label: "Projects" },
	{ href: "/publications", label: "Publications" },
	{ href: "/runs", label: "Runs" },
	{ href: "/members", label: "Members" },
	{ href: "/activity", label: "Activity" },
];

/** Shell for authenticated pages — redirects to /login without a session. */
export default function AppShell(props: ParentProps) {
	const navigate = useNavigate();
	const location = useLocation();

	onCleanup(
		onAuthExpired(() => {
			navigate("/login", { replace: true });
		}),
	);

	onSettled(() => {
		if (!hasSession()) {
			navigate("/login", { replace: true });
			return;
		}
		const token = getToken();
		void authApi
			.me()
			.then((res) => {
				if (token) setSession(token, res.member);
			})
			.catch(() => {
				// Network failures must not log the user out; a real 401 is
				// cleared centrally by the API client.
			});
	});

	async function logout() {
		try {
			await authApi.logout();
		} catch {
			// Best effort — the token is dropped locally either way.
		}
		clearSession();
		navigate("/login", { replace: true });
	}

	return (
		<div class="min-h-screen bg-paper">
			<header class="border-b border-line bg-paper-card">
				<div class="mx-auto flex max-w-6xl items-center justify-between px-4 py-3">
					<div class="flex items-center gap-6">
						<span class="font-semibold tracking-tight text-ink">elyoraa console</span>
						<nav class="flex items-center gap-1 text-sm">
							<For each={NAV}>
								{(item) => (
									<a
										href={item.href}
										class={`rounded px-2.5 py-1.5 ${
											location.pathname.startsWith(item.href)
												? "bg-neutral-900 text-white"
												: "text-neutral-600 hover:bg-neutral-100"
										}`}
									>
										{item.label}
									</a>
								)}
							</For>
						</nav>
					</div>
					<div class="flex items-center gap-3 text-sm">
						<Show when={getMember()}>
							{(member) => <span class="text-ink-3">{member().email}</span>}
						</Show>
						<Button variant="outlined" size="sm" onClick={logout}>
							Sign out
						</Button>
					</div>
				</div>
			</header>
			<main class="mx-auto max-w-6xl px-4 py-6">{props.children}</main>
		</div>
	);
}
