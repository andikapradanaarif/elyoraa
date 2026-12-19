import classNames from "classnames";
import { For, Show } from "solid-js";
import { createRipple } from "../utils/ripple";

export type PaginationProps = {
	total: number;
	pageSize: number;
	currentPage: number;
	onChangeCurrentPage: (page: number) => void;
	/** Optional selectable page-size choices (e.g. [10, 20, 50]). */
	pageSizeOptions?: number[];
	onChangePageSize?: (pageSize: number) => void;
	class?: string;
	name?: string;
	/** Hide the control entirely when everything fits on one page. */
	hideOnOnePage?: boolean;
	isFetching?: boolean;
};

/** Windowed page numbers around the current page: 1 … c-1 c c+1 … last. */
function pageItems(current: number, totalPage: number): (number | "…")[] {
	if (totalPage <= 7) {
		return Array.from({ length: totalPage }, (_, i) => i + 1);
	}
	const window = new Set<number>([1, 2, current - 1, current, current + 1, totalPage - 1, totalPage]);
	const pages = [...window].filter((p) => p >= 1 && p <= totalPage).sort((a, b) => a - b);
	const items: (number | "…")[] = [];
	let prev = 0;
	for (const p of pages) {
		if (prev && p - prev > 1) items.push("…");
		items.push(p);
		prev = p;
	}
	return items;
}

function PaginationItem(props: {
	isActive: boolean;
	label: string | number;
	onChangeCurrentPage: () => void;
	ariaLabel?: string;
	disabled?: boolean;
}) {
	let buttonRef: HTMLButtonElement | undefined;
	return (
		<button
			ref={(el) => (buttonRef = el)}
			type="button"
			aria-label={props.ariaLabel}
			aria-current={props.isActive ? "page" : undefined}
			class={classNames(
				"relative overflow-hidden min-w-8 h-8 px-2.5 rounded-[2px] border font-mono text-xs tabular-nums flex justify-center items-center transition-colors duration-150",
				props.isActive && "bg-primary-500 border-primary-500 text-on-primary font-medium",
				!props.isActive &&
					!props.disabled &&
					"bg-surface border-line-strong text-ink-2 hover:border-ink hover:text-ink cursor-pointer",
				!props.isActive && props.disabled && "bg-paper border-line text-ink-3/60 cursor-not-allowed",
			)}
			onClick={(e) => {
				if (props.disabled) return;
				if (buttonRef) {
					createRipple(buttonRef, { clientX: e.clientX, clientY: e.clientY });
				}
				props.onChangeCurrentPage();
			}}
			disabled={props.disabled}
		>
			{props.label}
		</button>
	);
}

/** Editorial pagination bar: "first–last of total" + optional page size + prev/next + windowed page numbers. */
export function Pagination(props: PaginationProps) {
	const totalPage = () => Math.max(1, Math.ceil(props.total / Math.max(props.pageSize, 1)));
	const firstItem = () => (props.total === 0 ? 0 : (props.currentPage - 1) * props.pageSize + 1);
	const lastItem = () => Math.min(props.currentPage * props.pageSize, props.total);
	const fetching = () => props.isFetching ?? false;

	return (
		<Show when={!((props.hideOnOnePage && totalPage() <= 1) || props.pageSize === 0) && props.total > 0}>
			<div
				class={classNames("flex flex-wrap items-center justify-between gap-3", props.class)}
				id={props.name ? `${props.name}-pagination` : undefined}
				role="region"
				aria-label="Pagination"
			>
				<div class="flex flex-wrap items-center gap-4">
					<span class="font-mono text-xs tabular-nums text-ink-2">
						Showing <strong class="font-medium text-ink">{firstItem()}–{lastItem()}</strong> of{" "}
						<strong class="font-medium text-ink">{props.total}</strong>
					</span>

					<Show when={props.pageSizeOptions && props.pageSizeOptions.length > 0 && props.onChangePageSize}>
						<div class="inline-flex items-center gap-1.5">
							<span class="font-mono text-[11px] text-ink-3">Rows</span>
							<div class="inline-flex border border-line-strong bg-surface rounded-[2px]">
								<For each={props.pageSizeOptions}>
									{(opt) => {
										const selected = () => opt === props.pageSize;
										return (
											<button
												type="button"
												onClick={() => {
													if (!selected()) props.onChangePageSize?.(opt);
												}}
												class={classNames(
													"px-2 py-1 font-mono text-[11px] tabular-nums transition-colors cursor-pointer",
													selected()
														? "bg-primary-500 text-on-primary font-medium"
														: "text-ink-2 hover:bg-paper-subtle hover:text-ink",
												)}
											>
												{opt}
											</button>
										);
									}}
								</For>
							</div>
						</div>
					</Show>
				</div>

				<div class="flex items-center gap-1">
					<PaginationItem
						isActive={false}
						label="‹"
						ariaLabel="Previous page"
						disabled={props.currentPage <= 1 || fetching()}
						onChangeCurrentPage={() => props.onChangeCurrentPage(props.currentPage - 1)}
					/>
					<For each={pageItems(props.currentPage, totalPage())}>
						{(item) => (
							<Show when={item !== "…"} fallback={<span class="px-1.5 font-mono text-xs text-ink-3">…</span>}>
								<PaginationItem
									isActive={item === props.currentPage}
									label={item as number}
									ariaLabel={`Page ${item}`}
									disabled={fetching()}
									onChangeCurrentPage={() => props.onChangeCurrentPage(item as number)}
								/>
							</Show>
						)}
					</For>
					<PaginationItem
						isActive={false}
						label="›"
						ariaLabel="Next page"
						disabled={props.currentPage >= totalPage() || fetching()}
						onChangeCurrentPage={() => props.onChangeCurrentPage(props.currentPage + 1)}
					/>
				</div>
			</div>
		</Show>
	);
}

export default Pagination;
