import { createRouter, defineRoute, defineRoutes, memoryHistory } from "@solidjs/router";
import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import LoginPage from "./LoginPage";
import { authApi } from "@/services/api";
import { clearSession, getToken, type Member } from "@/services/session";

const member: Member = {
	id: 1,
	email: "alice@example.com",
	role: "member",
	invited_by: "owner@example.com",
	created_at: new Date().toISOString(),
	pin_set: true,
};

function renderLogin(initialPath = "/login") {
	const routes = defineRoutes([
		defineRoute({ path: "/login", component: LoginPage }),
		defineRoute({ path: "/jobs", component: () => <div>jobs</div> }),
	]);
	const Router = createRouter({ routes, history: memoryHistory(initialPath) });
	const container = document.createElement("div");
	document.body.appendChild(container);
	const dispose = render(() => <Router>{(props) => props.children}</Router>, container);
	return { container, dispose };
}

function setInput(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new window.InputEvent("input", { bubbles: true, inputType: "insertText", data: value }));
}

async function flush() {
	await new Promise((resolve) => setTimeout(resolve, 0));
}

const originalSetupPin = authApi.setupPin;
const originalLogin = authApi.login;

afterEach(() => {
	authApi.setupPin = originalSetupPin;
	authApi.login = originalLogin;
	clearSession();
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("LoginPage", () => {
	it("defaults to PIN login and explicitly switches to setup-token mode", async () => {
		const { container, dispose } = renderLogin();
		await flush();
		expect(container.textContent).toContain("Sign in with your email and PIN.");
		expect(container.textContent).not.toContain("Setup token");

		const toggle = Array.from(container.querySelectorAll("button")).find((button) =>
			button.textContent?.includes("Have a setup token?"),
		);
		expect(toggle).toBeDefined();
		toggle?.click();
		await flush();

		expect(container.textContent).toContain("Use your one-time setup token to choose a PIN.");
		expect(container.textContent).toContain("Setup token");
		expect(container.textContent).toContain("Confirm PIN");
		expect(container.textContent).toContain("Set PIN and sign in");
		dispose();
	});

	it("honors setup query parameters and submits email, token, and PIN", async () => {
		const setupPin = vi.fn().mockResolvedValue({ token: "session-token", member });
		authApi.setupPin = setupPin;
		const { container, dispose } = renderLogin("/login?setup=one-time-token&email=alice%40example.com");
		await flush();

		const passwords = Array.from(container.querySelectorAll<HTMLInputElement>('input[type="password"]'));
		expect(passwords).toHaveLength(3);
		expect(passwords[0]?.value).toBe("one-time-token");
		const email = container.querySelector<HTMLInputElement>('input[type="email"]');
		expect(email?.value).toBe("alice@example.com");

		setInput(passwords[1]!, "123456");
		await flush();
		setInput(passwords[2]!, "123456");
		await flush();
		container.querySelector("form")?.dispatchEvent(new window.Event("submit", { bubbles: true, cancelable: true }));
		await flush();

		expect(setupPin).toHaveBeenCalledWith("alice@example.com", "one-time-token", "123456");
		expect(getToken()).toBe("session-token");
		dispose();
	});
	it("prefers fragment setup parameters that never reach server logs", async () => {
		const { container, dispose } = renderLogin("/login#setup=fragment-token&email=frag%40example.com");
		await flush();

		expect(container.textContent).toContain("Use your one-time setup token to choose a PIN.");
		const email = container.querySelector<HTMLInputElement>('input[type="email"]');
		expect(email?.value).toBe("frag@example.com");
		const passwords = Array.from(container.querySelectorAll<HTMLInputElement>('input[type="password"]'));
		expect(passwords[0]?.value).toBe("fragment-token");
		dispose();
	});

});
