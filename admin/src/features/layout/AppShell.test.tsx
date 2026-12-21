import { createRouter, defineRoute, defineRoutes, memoryHistory } from "@solidjs/router";
import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import AppShell from "./AppShell";
import { authApi } from "@/services/api";
import { clearSession, getMember, setSession, type Member } from "@/services/session";

const staleMember: Member = {
	id: 1,
	email: "stale@example.com",
	role: "member",
	invited_by: "owner@example.com",
	created_at: new Date().toISOString(),
	pin_set: true,
};

const freshMember: Member = { ...staleMember, email: "fresh@example.com" };

function renderShell() {
	const routes = defineRoutes([
		defineRoute({
			component: AppShell,
			children: [defineRoute({ path: "/jobs", component: () => <div>jobs page</div> })],
		}),
	]);
	const Router = createRouter({ routes, history: memoryHistory("/jobs") });
	const container = document.createElement("div");
	document.body.appendChild(container);
	const dispose = render(() => <Router>{(props) => props.children}</Router>, container);
	return { container, dispose };
}

async function flush(times = 3) {
	for (let i = 0; i < times; i++) {
		await new Promise((resolve) => setTimeout(resolve, 0));
	}
}

const originalMe = authApi.me;

afterEach(() => {
	authApi.me = originalMe;
	clearSession();
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("AppShell", () => {
	it("validates and refreshes the stored session on mount", async () => {
		setSession("stored-token", staleMember);
		authApi.me = vi.fn().mockResolvedValue({ member: freshMember });
		const { container, dispose } = renderShell();
		await flush(5);

		expect(authApi.me).toHaveBeenCalled();
		expect(getMember()?.email).toBe("fresh@example.com");
		expect(container.textContent).toContain("jobs page");
		dispose();
	});
});
