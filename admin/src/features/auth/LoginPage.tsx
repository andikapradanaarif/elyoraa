import { useLocation, useNavigate } from "@solidjs/router";
import { createSignal, onSettled, Show, untrack } from "solid-js";
import { Alert, Button, Input } from "@/components";
import { ApiError, authApi } from "@/services/api";
import { hasSession, setSession } from "@/services/session";

/**
 * Sign-in with email + 6-digit PIN. First-time account setup is an explicit
 * mode requiring the one-time token supplied by the master admin — never an
 * automatic login fallback, so account state is not enumerable.
 */
export default function LoginPage() {
	const navigate = useNavigate();
	const location = useLocation();
	const query = new URLSearchParams(untrack(() => location.search));
	// Fragment parameters never reach nginx/access logs and are the preferred
	// setup-link form. Query parameters remain only for backwards-compatible
	// legacy links and are stripped below before they can persist in history.
	const fragment = new URLSearchParams(untrack(() => location.hash).replace(/^#/, ""));
	const querySetupToken = fragment.get("setup") ?? query.get("setup") ?? "";
	const [mode, setMode] = createSignal<"login" | "setup">(querySetupToken ? "setup" : "login");
	const [email, setEmail] = createSignal(fragment.get("email") ?? query.get("email") ?? "");
	const [setupToken, setSetupToken] = createSignal(querySetupToken);
	const [pin, setPin] = createSignal("");
	const [confirm, setConfirm] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);

	onSettled(() => {
		if (querySetupToken || query.get("email") || fragment.get("email")) {
			// Setup tokens are bearer credentials: copy them into component state,
			// then remove them from the address bar and history entry.
			navigate("/login", { replace: true });
		}
		if (hasSession()) {
			navigate("/jobs", { replace: true });
		}
	});

	function switchMode(next: "login" | "setup") {
		setMode(next);
		setError("");
		setNotice("");
		setConfirm("");
	}

	async function submit(e: SubmitEvent) {
		e.preventDefault();
		if (busy()) return;
		setError("");
		setNotice("");
		if (!/^\d{6}$/.test(pin())) {
			setError("Enter a 6-digit PIN.");
			return;
		}
		if (mode() === "setup") {
			if (!setupToken().trim()) {
				setError("Enter your one-time setup token.");
				return;
			}
			if (pin() !== confirm()) {
				setError("PINs don't match.");
				return;
			}
		}
		setBusy(true);
		try {
			const res =
				mode() === "setup"
					? await authApi.setupPin(email().trim(), setupToken().trim(), pin())
					: await authApi.login(email().trim(), pin());
			setSession(res.token, res.member);
			navigate("/jobs", { replace: true });
		} catch (err) {
			if (err instanceof ApiError && err.status === 429) {
				setError("Too many failed attempts — try again later.");
			} else if (err instanceof ApiError && err.body) {
				setError(err.body);
			} else {
				setError("Sign-in failed — check your connection.");
			}
		} finally {
			setBusy(false);
		}
	}

	return (
		<div class="flex min-h-screen items-center justify-center bg-paper px-4">
			<div class="w-full max-w-sm rounded-[2px] border border-line bg-paper-card p-6 shadow-sm">
				<h1 class="mb-1 text-lg font-semibold tracking-tight text-ink">elyoraa console</h1>
				<p class="mb-5 text-sm text-ink-2">
					{mode() === "setup"
						? "Use your one-time setup token to choose a PIN."
						: "Sign in with your email and PIN."}
				</p>
				<Show when={notice()}>
					<div class="mb-3">
						<Alert severity="info">{notice()}</Alert>
					</div>
				</Show>
				<Show when={error()}>
					<div class="mb-3">
						<Alert severity="error">{error()}</Alert>
					</div>
				</Show>
				<form onSubmit={submit} class="flex flex-col gap-4">
					<Input
						label="Email"
						type="email"
						required
						autoComplete="username"
						value={email()}
						onInput={(e) => setEmail(e.currentTarget.value)}
					/>
					<Show when={mode() === "setup"}>
						<Input
							label="Setup token"
							type="password"
							required
							autoComplete="off"
							value={setupToken()}
							onInput={(e) => setSetupToken(e.currentTarget.value)}
						/>
					</Show>
					<Input
						label="PIN"
						type="password"
						required
						inputMode="numeric"
						maxLength={6}
						autoComplete={mode() === "setup" ? "new-password" : "current-password"}
						value={pin()}
						onInput={(e) => setPin(e.currentTarget.value)}
					/>
					<Show when={mode() === "setup"}>
						<Input
							label="Confirm PIN"
							type="password"
							required
							inputMode="numeric"
							maxLength={6}
							autoComplete="new-password"
							value={confirm()}
							onInput={(e) => setConfirm(e.currentTarget.value)}
						/>
					</Show>
					<Button type="submit" isLoading={busy()} class="mt-1">
						{mode() === "setup" ? "Set PIN and sign in" : "Sign in"}
					</Button>
					<button
						type="button"
						class="self-center text-sm text-ink-2 underline-offset-2 hover:text-ink hover:underline"
						onClick={() => switchMode(mode() === "setup" ? "login" : "setup")}
					>
						{mode() === "setup" ? "Back to sign in" : "Have a setup token? Set your PIN"}
					</button>
				</form>
			</div>
		</div>
	);
}
