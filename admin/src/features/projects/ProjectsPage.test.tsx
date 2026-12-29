import { render } from "@solidjs/web";
import { afterEach, describe, expect, it, vi } from "vitest";
import ProjectsPage from "./ProjectsPage";
import { ApiError, type Project, projectsApi } from "@/services/api";

const project: Project = {
	id: 1,
	owner: "octo",
	repo: "repo",
	enabled: true,
	pr_review_enabled: true,
	issue_review_enabled: false,
	installation_id: 42,
	default_branch: "main",
	clone_status: "failed",
	clone_error: "clone exploded",
	model_override: "",
	settings: {},
	added_by: "admin@example.com",
	last_activity_at: new Date().toISOString(),
	created_at: new Date().toISOString(),
	updated_at: new Date().toISOString(),
};

function renderPage() {
	const container = document.createElement("div");
	document.body.appendChild(container);
	const dispose = render(() => <ProjectsPage />, container);
	return { container, dispose };
}

async function flush(times = 4) {
	for (let i = 0; i < times; i++) {
		await new Promise((resolve) => setTimeout(resolve, 0));
	}
}

function setInput(input: HTMLInputElement, value: string) {
	input.value = value;
	input.dispatchEvent(new window.InputEvent("input", { bubbles: true, inputType: "insertText", data: value }));
}

const originalList = projectsApi.list;
const originalAdd = projectsApi.add;
const originalUpdate = projectsApi.update;
const originalRetryClone = projectsApi.retryClone;
const originalRemove = projectsApi.remove;
const originalConfirm = window.confirm;

afterEach(() => {
	projectsApi.list = originalList;
	projectsApi.add = originalAdd;
	projectsApi.update = originalUpdate;
	projectsApi.retryClone = originalRetryClone;
	projectsApi.remove = originalRemove;
	window.confirm = originalConfirm;
	document.body.innerHTML = "";
	vi.restoreAllMocks();
});

describe("ProjectsPage", () => {
	it("renders DB project policy, clone state, metadata, and actions", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		const { container, dispose } = renderPage();
		await flush();

		expect(container.textContent).toContain("octo/repo");
		expect(container.textContent).toContain("failed");
		expect(container.textContent).toContain("clone exploded");
		expect(container.textContent).toContain("branch main");
		expect(container.textContent).toContain("Enabled");
		expect(container.textContent).toContain("PR reviews");
		expect(container.textContent).toContain("Issue reviews");
		expect(container.textContent).toContain("empty uses the server default");
		expect(container.textContent).toContain("Retry clone");
		expect(container.textContent).toContain("Remove");
		dispose();
	});

	it("patches a review toggle", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.update = vi.fn().mockResolvedValue({ ...project, pr_review_enabled: false });
		const { container, dispose } = renderPage();
		await flush();

		const toggle = container.querySelector<HTMLInputElement>('input[aria-label="PR reviews for octo/repo"]');
		expect(toggle).toBeDefined();
		toggle!.checked = false;
		toggle!.dispatchEvent(new window.Event("change", { bubbles: true }));
		await flush(5);

		expect(projectsApi.update).toHaveBeenCalledWith("octo", "repo", { pr_review_enabled: false });
		dispose();
	});

	it("saves an editable model override", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.update = vi.fn().mockResolvedValue({ ...project, model_override: "openai/gpt-5" });
		const { container, dispose } = renderPage();
		await flush();

		const input = container.querySelector<HTMLInputElement>('input[aria-label="Model override for octo/repo"]');
		expect(input).toBeDefined();
		setInput(input!, "openai/gpt-5");
		await flush();
		const save = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Save");
		expect(save).toBeDefined();
		save!.click();
		await flush(5);

		expect(projectsApi.update).toHaveBeenCalledWith("octo", "repo", { model_override: "openai/gpt-5" });
		dispose();
	});

	it("reverts a checkbox when its toggle patch fails", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.update = vi.fn().mockRejectedValue(new ApiError(500, "database unavailable"));
		const { container, dispose } = renderPage();
		await flush();

		const toggle = container.querySelector<HTMLInputElement>('input[aria-label="PR reviews for octo/repo"]');
		expect(toggle).toBeDefined();
		expect(toggle!.checked).toBe(true);
		toggle!.checked = false;
		toggle!.dispatchEvent(new window.Event("change", { bubbles: true }));
		await flush(6);

		expect(projectsApi.update).toHaveBeenCalledWith("octo", "repo", { pr_review_enabled: false });
		expect(toggle!.checked).toBe(true);
		expect(container.textContent).toContain("database unavailable");
		dispose();
	});

	it("syncs the input to the trimmed saved model override", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.update = vi.fn().mockResolvedValue({ ...project, model_override: "openai/gpt-5" });
		const { container, dispose } = renderPage();
		await flush();

		const input = container.querySelector<HTMLInputElement>('input[aria-label="Model override for octo/repo"]');
		expect(input).toBeDefined();
		setInput(input!, "  openai/gpt-5  ");
		await flush();
		const save = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.trim() === "Save");
		expect(save).toBeDefined();
		save!.click();
		await flush(6);

		expect(projectsApi.update).toHaveBeenCalledWith("octo", "repo", { model_override: "openai/gpt-5" });
		expect(input!.value).toBe("openai/gpt-5");
		dispose();
	});

	it("retries a failed clone", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.retryClone = vi.fn().mockResolvedValue({ ...project, clone_status: "cloning", clone_error: "" });
		const { container, dispose } = renderPage();
		await flush();

		const retry = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.includes("Retry clone"));
		expect(retry).toBeDefined();
		retry!.click();
		await flush(5);

		expect(projectsApi.retryClone).toHaveBeenCalledWith("octo", "repo");
		expect(container.textContent).toContain("retrying clone for octo/repo");
		dispose();
	});

	it("confirms and removes a project while mentioning preserved audit history", async () => {
		projectsApi.list = vi.fn().mockResolvedValue({ projects: [project], explicit_registry: false });
		projectsApi.remove = vi.fn().mockResolvedValue(undefined);
		const confirm = vi.fn().mockReturnValue(true);
		window.confirm = confirm;
		const { container, dispose } = renderPage();
		await flush();

		const remove = Array.from(container.querySelectorAll("button")).find((button) => button.textContent?.includes("Remove"));
		expect(remove).toBeDefined();
		remove!.click();
		await flush(5);

		expect(confirm).toHaveBeenCalledWith("Remove octo/repo? The bare clone is deleted; audit history is preserved.");
		expect(projectsApi.remove).toHaveBeenCalledWith("octo", "repo");
		dispose();
	});
});
