import { useNavigate } from "@solidjs/router";
import { createSignal, onSettled, Show } from "solid-js";
import { ApiError, authApi } from "@/services/api";
import { hasSession, setSession } from "@/services/session";

/**
 * Sign-in with email + 6-digit PIN. A member whose PIN was never set —
 * the master admin on first boot, or a fresh invitee — is switched to the
 * setup flow when the server answers 409.
 */
export default function LoginPage() {
	const navigate = useNavigate();
	const [mode, setMode] = createSignal<"login" | "setup">("login");
	const [email, setEmail] = createSignal("");
	const [pin, setPin] = createSignal("");
	const [confirm, setConfirm] = createSignal("");
	const [error, setError] = createSignal("");
	const [notice, setNotice] = createSignal("");
	const [busy, setBusy] = createSignal(false);

	onSettled(() => {
		if (hasSession()) {
			navigate("/jobs", { replace: true });
		}
	});

	async function submit(e: SubmitEvent) {
		e.preventDefault();
		if (busy()) return;
		setError("");
		setNotice("");
		if (!/^\d{6}$/.test(pin())) {
			setError("Enter a 6-digit PIN.");
			return;
		}
		if (mode() === "setup" && pin() !== confirm()) {
			setError("PINs don't match.");
			return;
		}
		setBusy(true);
		try {
			const res =
				mode() === "setup"
					? await authApi.setupPin(email().trim(), pin())
					: await authApi.login(email().trim(), pin());
			setSession(res.token, res.member);
			navigate("/jobs", { replace: true });
		} catch (err) {
			if (err instanceof ApiError && err.status === 409 && mode() === "login" && err.body.includes("setup")) {
				setMode("setup");
				setNotice("First sign-in for this account — choose your 6-digit PIN.");
			} else if (err instanceof ApiError && err.status === 429) {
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
		<div class="flex min-h-screen items-center justify-center bg-neutral-50 px-4">
			<div class="w-full max-w-sm rounded-lg border border-neutral-200 bg-white p-6 shadow-sm">
				<h1 class="mb-1 text-lg font-semibold tracking-tight">elyoraa console</h1>
				<p class="mb-5 text-sm text-neutral-500">
					{mode() === "setup" ? "Choose your PIN to finish setting up the account." : "Sign in with your email and PIN."}
				</p>
				<Show when={notice()}>
					<p class="mb-3 rounded border border-blue-200 bg-blue-50 px-3 py-2 text-sm text-blue-800">{notice()}</p>
				</Show>
				<Show when={error()}>
					<p class="mb-3 rounded border border-red-200 bg-red-50 px-3 py-2 text-sm text-red-800">{error()}</p>
				</Show>
				<form onSubmit={submit} class="flex flex-col gap-3">
					<label class="flex flex-col gap-1 text-sm">
						<span class="text-neutral-600">Email</span>
						<input
							type="email"
							required
							autocomplete="username"
							value={email()}
							onInput={(e) => setEmail(e.currentTarget.value)}
							class="rounded border border-neutral-300 px-3 py-2 outline-none focus:border-neutral-900"
						/>
					</label>
					<label class="flex flex-col gap-1 text-sm">
						<span class="text-neutral-600">PIN</span>
						<input
							type="password"
							required
							inputmode="numeric"
							maxlength={6}
							autocomplete={mode() === "setup" ? "new-password" : "current-password"}
							value={pin()}
							onInput={(e) => setPin(e.currentTarget.value)}
							class="rounded border border-neutral-300 px-3 py-2 outline-none focus:border-neutral-900"
						/>
					</label>
					<Show when={mode() === "setup"}>
						<label class="flex flex-col gap-1 text-sm">
							<span class="text-neutral-600">Confirm PIN</span>
							<input
								type="password"
								required
								inputmode="numeric"
								maxlength={6}
								autocomplete="new-password"
								value={confirm()}
								onInput={(e) => setConfirm(e.currentTarget.value)}
								class="rounded border border-neutral-300 px-3 py-2 outline-none focus:border-neutral-900"
							/>
						</label>
					</Show>
					<button
						type="submit"
						disabled={busy()}
						class="mt-1 rounded bg-neutral-900 px-3 py-2 text-sm font-medium text-white hover:bg-neutral-700 disabled:opacity-50"
					>
						{busy() ? "Signing in…" : mode() === "setup" ? "Set PIN and sign in" : "Sign in"}
					</button>
				</form>
			</div>
		</div>
	);
}
