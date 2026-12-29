import { For, Show } from "solid-js";
import { Chip } from "@/components";
import type { AgentMessage, AgentRun } from "@/services/api";

function prettyJSON(value: unknown): string {
	if (value === undefined || value === null || value === "") return "";
	try {
		return JSON.stringify(value, null, 2);
	} catch {
		return String(value);
	}
}

/** Ordered turn-by-turn execution trace for one agent run. */
export function RunTrace(props: { run?: AgentRun; messages: AgentMessage[]; loading?: boolean }) {
	return (
		<div class="flex flex-col gap-3">
			<Show when={props.run}>
				{(run) => (
					<div class="flex flex-wrap items-center gap-2 text-xs text-ink-2">
						<Chip size="sm" color="blue">{run().phase}</Chip>
						<span>{run().job_type}</span>
						<span>attempt {run().attempt}</span>
						<span>{run().resolved_model || run().requested_model || "model unavailable"}</span>
						<Show when={run().error}>
							<span class="text-danger-600">{run().error}</span>
						</Show>
					</div>
				)}
			</Show>
			<Show when={props.loading}>
				<div class="text-sm text-ink-3">Loading trace…</div>
			</Show>
			<Show when={!props.loading && props.messages.length === 0}>
				<div class="rounded border border-dashed border-line p-4 text-sm text-ink-3">
					No turn-by-turn messages recorded for this run.
				</div>
			</Show>
			<div class="flex flex-col gap-2">
				<For each={props.messages}>
					{(message) => (
						<article class="rounded border border-line bg-paper-card p-3">
							<header class="mb-2 flex flex-wrap items-center gap-2 text-xs text-ink-3">
								<Chip size="sm" color={message.role === "assistant" ? "green" : message.role === "tool" ? "blue" : "grey"}>
									{message.role}
								</Chip>
								<span>turn {message.turn}</span>
								<span>seq {message.seq}</span>
								<Show when={message.truncated}>
									<span class="text-ink-3">(truncated)</span>
								</Show>
								<Show when={message.tool_name}>
									<span class="font-mono text-ink-2">{message.tool_name}</span>
								</Show>
								<Show when={message.input_tokens || message.output_tokens || message.cached_tokens}>
									<span>
										tokens {message.input_tokens}/{message.output_tokens}/{message.cached_tokens}
									</span>
								</Show>
								<Show when={message.latency_ms}>
									<span>{message.latency_ms}ms</span>
								</Show>
							</header>
							<Show when={message.content}>
								<pre class="whitespace-pre-wrap break-words font-mono text-xs text-ink">{message.content}</pre>
							</Show>
							<Show when={prettyJSON(message.tool_calls)}>
								{(calls) => <pre class="whitespace-pre-wrap break-words font-mono text-xs text-ink">{calls()}</pre>}
							</Show>
							<Show when={prettyJSON(message.tool_args)}>
								{(args) => <pre class="mt-2 whitespace-pre-wrap break-words font-mono text-xs text-ink-2">args {args()}</pre>}
							</Show>
							<Show when={message.tool_error}>
								<div class="mt-2 text-xs text-danger-600">Tool call failed</div>
							</Show>
						</article>
					)}
				</For>
			</div>
		</div>
	);
}
