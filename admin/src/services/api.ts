/**
 * Console API client. `fetch` has no built-in timeout, so a half-open
 * connection after the machine sleeps can hang a request for minutes — every
 * call is bounded and 401s clear the session once, centrally.
 */
import { clearSession, getToken } from "./session";

const REQUEST_TIMEOUT_MS = 10_000;

export class ApiError extends Error {
	readonly status: number;
	readonly body: string;

	constructor(status: number, body: string) {
		super(body || `request failed (${status})`);
		this.status = status;
		this.body = body;
	}
}

const authExpiredListeners = new Set<() => void>();

/** Registers a callback fired when the server rejects the session token. */
export function onAuthExpired(listener: () => void): () => void {
	authExpiredListeners.add(listener);
	return () => authExpiredListeners.delete(listener);
}

async function request<T>(method: string, path: string, body?: unknown): Promise<T> {
	const headers: Record<string, string> = {};
	const token = getToken();
	if (token) headers.Authorization = `Bearer ${token}`;
	let payload: string | undefined;
	if (body !== undefined) {
		headers["Content-Type"] = "application/json";
		payload = JSON.stringify(body);
	}
	const res = await fetch(`/admin/api${path}`, {
		method,
		headers,
		body: payload,
		signal: AbortSignal.timeout(REQUEST_TIMEOUT_MS),
	});
	if (res.status === 401 && token) {
		clearSession();
		for (const listener of authExpiredListeners) listener();
	}
	if (res.status === 204) return undefined as T;
	let message = "";
	let parsed: unknown;
	const text = await res.text();
	try {
		parsed = text ? JSON.parse(text) : undefined;
		message = (parsed as { error?: string })?.error ?? "";
	} catch {
		message = text;
	}
	if (!res.ok) {
		throw new ApiError(res.status, message);
	}
	return parsed as T;
}

export const api = {
	get: <T>(path: string) => request<T>("GET", path),
	post: <T>(path: string, body?: unknown) => request<T>("POST", path, body),
	patch: <T>(path: string, body?: unknown) => request<T>("PATCH", path, body),
	del: <T>(path: string) => request<T>("DELETE", path),
};

// ---- typed endpoints ----

export interface Job {
	job_key: string;
	delivery_id: string;
	type: string;
	owner: string;
	repo: string;
	pr: number;
	status: string;
	error: string;
	attempts: number;
	enqueued_at: string;
	updated_at: string;
	finished_at?: string;
	trigger_author?: string;
}

export interface Project {
	id?: number;
	owner: string;
	repo: string;
	enabled?: boolean;
	pr_review_enabled?: boolean;
	issue_review_enabled?: boolean;
	installation_id?: number;
	default_branch?: string;
	clone_status?: "pending" | "cloning" | "ready" | "failed";
	clone_error?: string;
	model_override?: string;
	settings?: Record<string, unknown>;
	added_by?: string;
	last_activity_at?: string;
	created_at?: string;
	updated_at?: string;
	// Legacy disk-registry shape when the server runs without DATABASE_URL.
	state?: "ready" | "cloning" | "failed";
	error?: string;
}

export interface ProjectPatch {
	enabled?: boolean;
	pr_review_enabled?: boolean;
	issue_review_enabled?: boolean;
	model_override?: string;
	settings?: Record<string, unknown>;
}

export interface Activity {
	delivery_id: string;
	event_type: string;
	action: string;
	owner: string;
	repo: string;
	pr_number: number;
	status: string;
	error: string;
	received_at: string;
}


export interface PublishedFinding {
	root_cause?: string;
	baseline?: string;
	verification?: string;
	symbol?: string;
	category?: string;
	trigger?: string;
	consequence?: string;
	family?: string;
	regression_test?: string;
	side?: string;
	start_line?: number;
	end_line?: number;
	code_anchor?: string;
	path: string;
	line: number;
	severity: string;
	body: string;
}

export interface PublishedIssue {
	number: number;
	url: string;
	title: string;
}

export interface Publication {
	id: number;
	project_id?: number;
	owner: string;
	repo: string;
	subject_type: "pr" | "issue";
	subject_number: number;
	subject_title?: string;
	head_sha?: string;
	base_sha?: string;
	job_key: string;
	delivery_id?: string;
	job_type: string;
	trigger_kind?: string;
	trigger_author?: string;
	verdict?: string;
	evidence_complete?: boolean | null;
	recheck_state?: string;
	body: string;
	findings?: PublishedFinding[] | null;
	findings_count: number;
	blocking_count: number;
	created_issues?: PublishedIssue[] | null;
	github_kind: "pr_review" | "issue_comment" | "review_comment";
	github_id: number;
	github_url?: string;
	published_at: string;
}

export interface AgentRun {
	id: number;
	project_id?: number;
	publication_id?: number;
	owner: string;
	repo: string;
	subject_type: "pr" | "issue";
	subject_number: number;
	subject_title?: string;
	head_sha?: string;
	base_sha?: string;
	job_key: string;
	delivery_id?: string;
	trigger_kind?: string;
	trigger_author?: string;
	job_type: string;
	phase: string;
	attempt: number;
	runner: string;
	provider?: string;
	requested_model?: string;
	resolved_model?: string;
	status: string;
	error?: string;
	turns: number;
	tool_calls: number;
	repaired: boolean;
	input_tokens: number;
	output_tokens: number;
	cached_tokens: number;
	cache_write_tokens: number;
	duration_ms: number;
	started_at: string;
	finished_at?: string;
}

export interface AgentMessage {
	id: number;
	run_id: number;
	seq: number;
	turn: number;
	role: string;
	content: string;
	content_bytes: number;
	truncated: boolean;
	tool_calls?: unknown;
	tool_call_id?: string;
	tool_name?: string;
	tool_args?: unknown;
	tool_error?: boolean;
	input_tokens: number;
	output_tokens: number;
	cached_tokens: number;
	latency_ms: number;
	stop_reason?: string;
	created_at: string;
}

export interface LoginResponse {
	token: string;
	member: import("./session").Member;
}

export const authApi = {
	login: (email: string, pin: string) => api.post<LoginResponse>("/auth/login", { email, pin }),
	setupPin: (email: string, setupToken: string, pin: string) =>
		api.post<LoginResponse>("/auth/setup-pin", { email, setup_token: setupToken, pin }),
	logout: () => api.post<void>("/auth/logout"),
	me: () => api.get<{ member: import("./session").Member }>("/auth/me"),
};

export const jobsApi = {
	list: (params: Record<string, string>) => {
		const qs = new URLSearchParams(Object.entries(params).filter(([, v]) => v !== "")).toString();
		return api.get<{ jobs: Job[] }>(`/jobs${qs ? `?${qs}` : ""}`);
	},
};

export const projectsApi = {
	list: () => api.get<{ projects: Project[]; explicit_registry: boolean }>("/projects"),
	add: (owner: string, repo: string) => api.post<Project | { cloning: boolean }>("/projects", { owner, repo }),
	update: (owner: string, repo: string, patch: ProjectPatch) =>
		api.patch<Project>(`/projects/${owner}/${repo}`, patch),
	retryClone: (owner: string, repo: string) => api.post<Project>(`/projects/${owner}/${repo}/retry-clone`),
	remove: (owner: string, repo: string) => api.del<void>(`/projects/${owner}/${repo}`),
};

export const membersApi = {
	list: () => api.get<{ members: import("./session").Member[] }>("/members"),
	invite: (email: string) =>
		api.post<{ member: import("./session").Member; setup_token: string }>("/members", { email }),
	remove: (id: number) => api.del<void>(`/members/${id}`),
};

export const activityApi = {
	list: (params: Record<string, string>) => {
		const qs = new URLSearchParams(Object.entries(params).filter(([, v]) => v !== "")).toString();
		return api.get<{ activities: Activity[] }>(`/activities${qs ? `?${qs}` : ""}`);
	},
};

export const auditApi = {
	listPublications: (params: Record<string, string>) => {
		const qs = new URLSearchParams(Object.entries(params).filter(([, v]) => v !== "")).toString();
		return api.get<{ publications: Publication[] }>(`/publications${qs ? `?${qs}` : ""}`);
	},
	getPublication: (id: number) =>
		api.get<{ publication: Publication; runs: AgentRun[] }>(`/publications/${id}`),
	listRuns: (params: Record<string, string>) => {
		const qs = new URLSearchParams(Object.entries(params).filter(([, v]) => v !== "")).toString();
		return api.get<{ runs: AgentRun[] }>(`/runs${qs ? `?${qs}` : ""}`);
	},
	getRun: (id: number) => api.get<{ run: AgentRun }>(`/runs/${id}`),
	getRunMessages: (id: number) =>
		api.get<{ run: AgentRun; messages: AgentMessage[] }>(`/runs/${id}/messages`),
};
