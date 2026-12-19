import { useNavigate } from "@solidjs/router";
import { createSignal, onSettled, Show } from "solid-js";
import { Alert, Button, Input } from "@/components";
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
		<div class="flex min-h-screen items-center justify-center bg-paper px-4">
			<div class="w-full max-w-sm rounded-[2px] border border-line bg-paper-card p-6 shadow-sm">
				<h1 class="mb-1 text-lg font-semibold tracking-tight text-ink">elyoraa console</h1>
				<p class="mb-5 text-sm text-ink-2">
					{mode() === "setup" ? "Choose your PIN to finish setting up the account." : "Sign in with your email and PIN."}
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
				</form>
			</div>
		</div>
	);
}
