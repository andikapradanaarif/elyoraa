import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import MembersPage from "./MembersPage";
import { membersApi } from "@/services/api";
import { clearSession, setSession, type Member } from "@/services/session";

const master: Member = {
	id: 1,
	email: "owner@example.com",
	role: "admin",
	invited_by: "",
	created_at: new Date().toISOString(),
	pin_set: true,
};

const invitedMember: Member = {
	id: 2,
	email: "teammate@example.com",
	role: "member",
	invited_by: master.email,
	created_at: new Date().toISOString(),
	pin_set: false,
};

function setInput(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new window.InputEvent("input", { bubbles: true, inputType: "insertText", data: value }));
}

async function flush(times = 3) {
	for (let i = 0; i < times; i++) {
		await new Promise((resolve) => setTimeout(resolve, 0));
	}
}

const originalList = membersApi.list;
const originalInvite = membersApi.invite;

afterEach(() => {
	membersApi.list = originalList;
	membersApi.invite = originalInvite;
	clearSession();
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("MembersPage", () => {
	it("shows the one-time setup token returned by an invite", async () => {
		setSession("master-session", master);
		membersApi.list = vi.fn().mockResolvedValue({ members: [master] });
		membersApi.invite = vi.fn().mockResolvedValue({ member: invitedMember, setup_token: "one-time-setup-token" });

		const container = document.createElement("div");
		document.body.appendChild(container);
		const dispose = render(() => <MembersPage />, container);
		await flush();

		const input = container.querySelector<HTMLInputElement>('input[type="email"]');
		expect(input).toBeDefined();
		setInput(input!, invitedMember.email);
		await flush();
		container.querySelector("form")?.dispatchEvent(new window.Event("submit", { bubbles: true, cancelable: true }));
		await flush(5);

		expect(membersApi.invite).toHaveBeenCalledWith(invitedMember.email);
		expect(container.textContent).toContain("One-time setup token for teammate@example.com");
		expect(container.textContent).toContain("one-time-setup-token");
		expect(container.textContent).toContain("expires in 24 hours");
		dispose();
	});
});
