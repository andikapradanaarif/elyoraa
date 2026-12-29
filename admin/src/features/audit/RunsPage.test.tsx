import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import RunsPage from "./RunsPage";
import { type AgentRun, auditApi } from "@/services/api";

const run: AgentRun = {
	id: 5,
	owner: "octo",
	repo: "repo",
	subject_type: "pr",
	subject_number: 12,
	job_key: "octo/repo/12/head",
	job_type: "review",
	phase: "reconcile",
	attempt: 2,
	runner: "crush",
	requested_model: "provider/requested",
	resolved_model: "provider/resolved",
	status: "completed",
	turns: 0,
	tool_calls: 3,
	repaired: true,
	input_tokens: 100,
	output_tokens: 20,
	cached_tokens: 10,
	cache_write_tokens: 4,
	duration_ms: 1500,
	started_at: new Date().toISOString(),
};

function renderPage() {
	const container = document.createElement("div");
	document.body.appendChild(container);
	const dispose = render(() => <RunsPage />, container);
	return { container, dispose };
}


function setInput(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new window.InputEvent("input", { bubbles: true, inputType: "insertText", data: value }));
}


async function chooseSelect(container: HTMLElement, index: number, label: string) {
	const trigger = container.querySelectorAll<HTMLElement>('[role="combobox"]')[index];
	expect(trigger).toBeDefined();
	trigger.click();
	await flush();
	const option = Array.from(document.body.querySelectorAll<HTMLElement>('[role="option"]')).find(
		(el) => el.textContent?.trim() === label,
	);
	expect(option).toBeDefined();
	option!.click();
	await flush();
}

async function flush(times = 5) {
	for (let i = 0; i < times; i++) {
		await new Promise((resolve) => setTimeout(resolve, 0));
	}
}

const originalList = auditApi.listRuns;
const originalMessages = auditApi.getRunMessages;

afterEach(() => {
	auditApi.listRuns = originalList;
	auditApi.getRunMessages = originalMessages;
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("RunsPage", () => {
	it("renders run metadata and inspects an empty Crush trace", async () => {
		auditApi.listRuns = vi.fn().mockResolvedValue({ runs: [run] });
		auditApi.getRunMessages = vi.fn().mockResolvedValue({ run, messages: [] });
		const { container, dispose } = renderPage();
		await flush();

		expect(container.textContent).toContain("octo/repo");
		expect(container.textContent).toContain("reconcile");
		expect(container.textContent).toContain("provider/resolved");
		expect(container.textContent).toContain("3 tools · 0 turns · 100/20/10 tok");

		const inspect = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Inspect");
		expect(inspect).toBeDefined();
		inspect!.click();
		await flush();

		expect(auditApi.getRunMessages).toHaveBeenCalledWith(5);
		expect(container.textContent).toContain("reconcile run #5");
		expect(container.textContent).toContain("No turn-by-turn messages recorded for this run.");
		dispose();
	});

	it("renders ordered agent messages when a trace exists", async () => {
		auditApi.listRuns = vi.fn().mockResolvedValue({ runs: [run] });
		auditApi.getRunMessages = vi.fn().mockResolvedValue({
			run,
			messages: [
				{
					id: 1,
					run_id: 5,
					seq: 1,
					turn: 1,
					role: "assistant",
					content: "I found a blocker.",
					content_bytes: 18,
					truncated: false,
					input_tokens: 10,
					output_tokens: 4,
					cached_tokens: 0,
					latency_ms: 25,
					created_at: new Date().toISOString(),
				},
				{
					id: 2,
					run_id: 5,
					seq: 2,
					turn: 1,
					role: "assistant",
					content: "",
					content_bytes: 0,
					truncated: true,
					tool_calls: [{ name: "read_file", arguments: { path: "src/app.ts" } }],
					input_tokens: 10,
					output_tokens: 2,
					cached_tokens: 0,
					latency_ms: 20,
					created_at: new Date().toISOString(),
				},
			],
		});
		const { container, dispose } = renderPage();
		await flush();
		const inspect = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Inspect");
		inspect!.click();
		await flush();

		expect(container.textContent).toContain("I found a blocker.");
		expect(container.textContent).toContain("read_file");
		expect(container.textContent).toContain("(truncated)");
		expect(container.textContent).toContain("turn 1");
		expect(container.textContent).not.toContain("No turn-by-turn messages recorded for this run.");
		dispose();
	});

	it("applies repository and phase filters", async () => {
		auditApi.listRuns = vi.fn().mockResolvedValue({ runs: [] });
		const { container, dispose } = renderPage();
		await flush();
		(auditApi.listRuns as ReturnType<typeof vi.fn>).mockClear();

		const input = container.querySelector<HTMLInputElement>('input[placeholder="andikapradanaarif/borneo"]');
		setInput(input!, "octo/repo");
		await chooseSelect(container, 1, "discovery");
		await chooseSelect(container, 2, "completed");
		const form = container.querySelector("form");
		form!.dispatchEvent(new window.Event("submit", { bubbles: true, cancelable: true }));
		await flush();

		expect(auditApi.listRuns).toHaveBeenCalledWith({
			repo: "octo/repo",
			subject_type: "",
			phase: "discovery",
			status: "completed",
			limit: "200",
		});
		dispose();
	});
});
