import classNames from "classnames";
import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";

export type ChipColor =
	| "red"
	| "yellow"
	| "blue"
	| "green"
	| "grey"
	| "default"
	| "orange"
	| "indigo"
	| "pink"
	| "custom";
export type ChipSize = "sm" | "md" | "lg";
export type ChipVariant = "subtle" | "solid";

export type ChipProps = {
	value?: string;
	onRemove?: (value: string) => void;
	removeAriaLabel?: string;
	color?: ChipColor;
	class?: string;
	colorClass?: string;
	size?: ChipSize;
	variant?: ChipVariant;
	children?: JSX.Element;
};

export function Chip(props: ChipProps) {
	const color = () => props.color ?? "default";
	const size = () => props.size ?? "md";
	const variant = () => props.variant ?? "subtle";
	const isSolid = () => variant() === "solid";

	const colorClass = () =>
		color() === "custom"
			? ""
			: isSolid()
				? `${solidBgColorMap[color()]} ${color() === "indigo" || color() === "default" ? "text-on-primary" : "text-white"}`
				: `${bgColorMap[color()]} ${fontColorMap[color()]}`;

	return (
		<div
			class={classNames(
				"inline-block rounded-[2px] border cursor-default text-center font-mono tracking-wide",
				colorClass(),
				sizeMap[size()],
				props.class,
				props.colorClass,
			)}
		>
			<div class="flex justify-between items-center">
				<span class={classNames({ "mr-1.5": !!props.onRemove && !!props.value })}>
					{props.children}
				</span>
				<Show when={props.onRemove && props.value}>
					<span
						role="button"
						tabindex={0}
						aria-label={props.removeAriaLabel ?? "Remove"}
						class="font-bold cursor-pointer inline-flex items-center"
						onClick={(e) => {
							e.stopPropagation();
							if (props.value !== undefined) props.onRemove?.(props.value);
						}}
						onKeyDown={(e) => {
							if (e.key === "Enter" || e.key === " ") {
								e.preventDefault();
								e.stopPropagation();
								if (props.value !== undefined) props.onRemove?.(props.value);
							}
						}}
					>
						<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24" aria-hidden="true">
							<path stroke-linecap="round" stroke-linejoin="round" stroke-width={2} d="M6 18L18 6M6 6l12 12" />
						</svg>
					</span>
				</Show>
			</div>
		</div>
	);
}

const bgColorMap: Record<ChipColor, string> = {
	red: "bg-danger-50 border-danger-200 dark:bg-danger-950/60 dark:border-danger-800",
	yellow: "bg-warning-50 border-warning-200 dark:bg-warning-950/60 dark:border-warning-800",
	blue: "bg-info-50 border-info-200 dark:bg-info-950/60 dark:border-info-800",
	green: "bg-success-50 border-success-200 dark:bg-success-950/60 dark:border-success-800",
	grey: "bg-neutral-200/80 border-line dark:bg-neutral-800/70 dark:border-neutral-700",
	default: "bg-neutral-200/80 border-line dark:bg-neutral-800/70 dark:border-neutral-700",
	orange: "bg-warning-50 border-warning-200 dark:bg-warning-950/60 dark:border-warning-800",
	indigo: "bg-neutral-200/80 border-line-strong dark:bg-neutral-800/70 dark:border-neutral-600",
	pink: "bg-pink-50 border-pink-200 dark:bg-pink-950/60 dark:border-pink-800",
	custom: "border-transparent",
};

const solidBgColorMap: Record<ChipColor, string> = {
	red: "bg-danger-600 border-danger-600",
	yellow: "bg-warning-700 border-warning-700",
	blue: "bg-info-600 border-info-600",
	green: "bg-success-600 border-success-600",
	grey: "bg-neutral-700 border-neutral-700",
	default: "bg-primary-500 border-primary-500",
	orange: "bg-warning-700 border-warning-700",
	indigo: "bg-primary-500 border-primary-500",
	pink: "bg-pink-600 border-pink-600",
	custom: "border-transparent",
};

const fontColorMap: Record<ChipColor, string> = {
	red: "text-danger-600 dark:text-danger-300",
	yellow: "text-warning-700 dark:text-warning-300",
	blue: "text-info-600 dark:text-info-300",
	green: "text-success-700 dark:text-success-300",
	grey: "text-ink-2",
	default: "text-ink",
	orange: "text-warning-700 dark:text-warning-300",
	indigo: "text-ink",
	pink: "text-pink-700 dark:text-pink-300",
	custom: "",
};

const sizeMap: Record<ChipSize, string> = {
	sm: "py-0.5 px-1.5 text-[10px]",
	md: "py-0.5 px-2 text-[11px]",
	lg: "py-1 px-2.5 text-xs",
};

export default Chip;
