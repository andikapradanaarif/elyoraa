import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import PublicationsPage from "./PublicationsPage";
import { type AgentRun, type Publication, auditApi } from "@/services/api";

const publication: Publication = {
	id: 9,
	owner: "octo",
	repo: "repo",
	subject_type: "pr",
	subject_number: 12,
	subject_title: "Improve queueing",
	job_key: "octo/repo/12/head",
	job_type: "review",
	verdict: "request_changes",
	evidence_complete: true,
	body: "Published review body",
	findings: [{ path: "src/app.ts", line: 42, severity: "high", body: "Nil dereference" }],
	findings_count: 1,
	blocking_count: 1,
	created_issues: [{ number: 44, url: "https://github.example/octo/repo/issues/44", title: "Follow up" }],
	github_kind: "pr_review",
	github_id: 99,
	github_url: "https://github.example/octo/repo/pull/12#pullrequestreview-99",
	published_at: new Date().toISOString(),
};

const run: AgentRun = {
	id: 5,
	publication_id: 9,
	owner: "octo",
	repo: "repo",
	subject_type: "pr",
	subject_number: 12,
	job_key: "octo/repo/12/head",
	job_type: "review",
	phase: "discovery",
	attempt: 1,
	runner: "crush",
	requested_model: "provider/model",
	resolved_model: "provider/model",
	status: "completed",
	turns: 0,
	tool_calls: 2,
	repaired: false,
	input_tokens: 100,
	output_tokens: 20,
	cached_tokens: 10,
	cache_write_tokens: 0,
	duration_ms: 1200,
	started_at: new Date().toISOString(),
};

function renderPage() {
	const container = document.createElement("div");
	document.body.appendChild(container);
	const dispose = render(() => <PublicationsPage />, container);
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

const originalList = auditApi.listPublications;
const originalGet = auditApi.getPublication;
const originalMessages = auditApi.getRunMessages;

afterEach(() => {
	auditApi.listPublications = originalList;
	auditApi.getPublication = originalGet;
	auditApi.getRunMessages = originalMessages;
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("PublicationsPage", () => {
	it("renders publications and inspects findings, created issues, and linked runs", async () => {
		auditApi.listPublications = vi.fn().mockResolvedValue({ publications: [publication] });
		auditApi.getPublication = vi.fn().mockResolvedValue({ publication, runs: [run] });
		auditApi.getRunMessages = vi.fn().mockResolvedValue({ run, messages: [] });
		const { container, dispose } = renderPage();
		await flush();

		expect(container.textContent).toContain("octo/repo");
		expect(container.textContent).toContain("Improve queueing");
		expect(container.textContent).toContain("request_changes");
		expect(container.textContent).toContain("evidence complete");

		const inspect = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Inspect");
		expect(inspect).toBeDefined();
		inspect!.click();
		await flush();

		expect(auditApi.getPublication).toHaveBeenCalledWith(9);
		expect(container.textContent).toContain("Published review body");
		expect(container.textContent).toContain("src/app.ts:42");
		expect(container.textContent).toContain("Nil dereference");
		expect(container.textContent).toContain("#44 Follow up");
		expect(container.textContent).toContain("discovery");

		const trace = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Trace");
		expect(trace).toBeDefined();
		trace!.click();
		await flush();
		expect(auditApi.getRunMessages).toHaveBeenCalledWith(5);
		expect(container.textContent).toContain("No turn-by-turn messages recorded for this run.");
		dispose();
	});

	it("applies repository, subject, and verdict filters", async () => {
		auditApi.listPublications = vi.fn().mockResolvedValue({ publications: [] });
		const { container, dispose } = renderPage();
		await flush();
		(auditApi.listPublications as ReturnType<typeof vi.fn>).mockClear();

		const input = container.querySelector<HTMLInputElement>('input[placeholder="andikapradanaarif/borneo"]');
		expect(input).toBeDefined();
		setInput(input!, "octo/repo");
		await chooseSelect(container, 0, "PR");
		await chooseSelect(container, 1, "request_changes");
		const form = container.querySelector("form");
		form!.dispatchEvent(new window.Event("submit", { bubbles: true, cancelable: true }));
		await flush();

		expect(auditApi.listPublications).toHaveBeenCalledWith({
			repo: "octo/repo",
			subject_type: "pr",
			verdict: "request_changes",
			limit: "200",
		});
		dispose();
	});
});
