import classNames from "classnames";
import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";

export type AlertSeverity = "success" | "info" | "warning" | "error" | "custom";

export type AlertProps = {
	severity?: AlertSeverity;
	children?: JSX.Element;
	class?: string;
	colorClass?: string;
	/** Shows a close button. */
	onClose?: () => void;
};

const severityStyles: Record<AlertSeverity, string> = {
	success:
		"bg-success-50 border-success-300 text-success-800 dark:bg-success-950/60 dark:border-success-800 dark:text-success-300",
	info: "bg-surface border-line-strong text-ink dark:bg-neutral-900 dark:border-neutral-700",
	warning:
		"bg-warning-50 border-warning-300 text-warning-800 dark:bg-warning-950/60 dark:border-warning-800 dark:text-warning-300",
	error:
		"bg-danger-50 border-danger-300 text-danger-800 dark:bg-danger-950/60 dark:border-danger-800 dark:text-danger-300",
	custom: "",
};

/** Inline alert banner for surfacing errors, confirmations, and status notices. */
export function Alert(props: AlertProps) {
	const severity = () => props.severity ?? "info";

	return (
		<div
			role="alert"
			class={classNames(
				"w-full rounded-[2px] border px-4 py-2.5 flex items-center gap-3",
				severityStyles[severity()],
				props.class,
				props.colorClass,
			)}
		>
			<div class="min-w-0 flex-1 text-sm">{props.children}</div>
			<Show when={props.onClose}>
				<button
					type="button"
					onClick={() => props.onClose?.()}
					aria-label="Close alert"
					class="flex-none rounded-[2px] p-1 cursor-pointer hover:bg-black/5 dark:hover:bg-white/10 focus:outline-none"
				>
					<svg class="h-4 w-4" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
						<path stroke-linecap="round" stroke-linejoin="round" stroke-width={1.75} d="M6 18L18 6M6 6l12 12" />
					</svg>
				</button>
			</Show>
		</div>
	);
}

export default Alert;
