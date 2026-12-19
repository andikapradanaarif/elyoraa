import type { JSX } from "@solidjs/web";
import classNames from "classnames";
import { createSignal, For, Show } from "solid-js";
import { EmptyData } from "./EmptyData";
import type { PaginationProps } from "./Pagination";
import { Pagination } from "./Pagination";
import { Skeleton } from "./Skeleton";

/** set each record must has a key */
export interface InitRecordType {
	key: string | number;
}

/** table size type */
export type TableSizeType = "middle" | "small";

/** table sort type */
export type TableSortType = "ascending" | "descending" | undefined;

/** Table Column */
export interface TableColumn<RecordType extends InitRecordType> {
	/** set the className of the column */
	class?: string;
	/** access the value from the `fnDataIndex` attribute */
	fnDataIndex: (item: RecordType) => string | number | boolean;
	/** set the title of column */
	label: string | JSX.Element;
	/** custom render fn */
	render?: (record: RecordType) => JSX.Element;
	/** sorter table column */
	sort?: TableSortType;
	/** onChangeSort event handler */
	onChangeSort?: (value: TableSortType) => void;
}

export type TableExpandRenderMode = "wrapped" | "unwrapped";

/** Expandable row configuration */
export interface TableExpandable<RecordType extends InitRecordType> {
	expandedRowRender: (record: RecordType) => JSX.Element;
	rowExpandable?: (record: RecordType) => boolean;
	defaultExpandedRowKeys?: (string | number)[];
	onExpand?: (expanded: boolean, record: RecordType) => void;
	renderMode?: TableExpandRenderMode;
}

/** Table Component Props */
export interface TableProps<RecordType extends InitRecordType> {
	tableId: string;
	columns: TableColumn<RecordType>[];
	dataSource: RecordType[];
	isLoading?: boolean;
	class?: string;
	pagination?: Omit<PaginationProps, "name">;
	size?: TableSizeType;
	emptyText?: string;
	onRowClick?: (record: RecordType) => void;
	/** Optional per-row extra class (e.g. highlight unsaved inline edits). */
	rowClass?: (record: RecordType) => string | undefined;
	mobileRowRender?: (record: RecordType) => JSX.Element;
	expandable?: TableExpandable<RecordType>;
	loadingRowCount?: number;
	ref?: (el: HTMLDivElement) => void;
}

const tableHeaderMapSize: Record<TableSizeType, string> = {
	middle: "py-3.5 px-4",
	small: "py-3 px-4",
};

const tableBodyMapSize: Record<TableSizeType, string> = {
	middle: "md:py-4 md:px-4",
	small: "md:py-3 md:px-4",
};

function formatCellValue(value: string | number | boolean): string | number {
	if (value === "" || value === undefined || value === null) return "—";
	if (typeof value === "boolean") return value ? "Yes" : "No";
	return value;
}

function ChevronRightIcon(props: { class?: string }) {
	return (
		<svg class={props.class} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
			<path d="M13.1717 12.0007L8.22192 7.05093L9.63614 5.63672L16.0001 12.0007L9.63614 18.3646L8.22192 16.9504L13.1717 12.0007Z" />
		</svg>
	);
}

function ExpandUpDownIcon(props: { class?: string }) {
	return (
		<svg class={props.class} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
			<path d="M18.2072 9.0428L12.0001 2.83569L5.79297 9.0428L7.20718 10.457L12.0001 5.66409L16.793 10.457L18.2072 9.0428ZM5.79297 14.9572L12.0001 21.1643L18.2072 14.9572L16.793 13.543L12.0001 18.3359L7.20718 13.543L5.79297 14.9572Z" />
		</svg>
	);
}

function ArrowDropUpIcon(props: { class?: string }) {
	return (
		<svg class={props.class} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
			<path d="M12 11.8284L9.17154 14.6569L7.75732 13.2426L12 9L16.2426 13.2426L14.8284 14.6569L12 11.8284Z" />
		</svg>
	);
}

function TableSorter(props: { sort?: TableSortType }) {
	return (
		<Show
			when={props.sort !== undefined}
			fallback={
				<div class="relative ml-1.5 table-sorter text-ink-3">
					<ExpandUpDownIcon class="w-3.5 h-3.5 transition-all duration-200" />
				</div>
			}
		>
			<div class="relative ml-1.5 table-sorter">
				<ArrowDropUpIcon
					class={classNames("w-4 h-4 transition-all duration-200 text-ink", {
						"-rotate-180": props.sort === "ascending",
					})}
				/>
			</div>
		</Show>
	);
}

function TableHeader<RecordType extends InitRecordType>(props: {
	columns: TableColumn<RecordType>[];
	tableId: string;
	size: TableSizeType;
	hasExpandable: boolean;
}) {
	return (
		<thead
			id={`${props.tableId}-header`}
			class="hidden border-b border-line-strong bg-paper-subtle/80 md:table-header-group"
		>
			<tr>
				<Show when={props.hasExpandable}>
					<th class={classNames("w-10 text-left", tableHeaderMapSize[props.size])} />
				</Show>
				<For each={props.columns}>
					{(column) => (
						<th
							class={classNames(
								"text-left transition-colors",
								tableHeaderMapSize[props.size],
								{
									"cursor-pointer hover:bg-neutral-300/60": !!column.onChangeSort,
									"bg-neutral-300/45": column.sort !== undefined,
								},
								column.class,
							)}
							onClick={() => {
								if (column.onChangeSort) {
									const nextValue: TableSortType = (() => {
										switch (column.sort) {
											case "ascending":
												return "descending";
											case "descending":
												return undefined;
											default:
												return "ascending";
										}
									})();
									column.onChangeSort(nextValue);
								}
							}}
						>
							<div class="inline-flex items-center gap-1">
								<span class="font-mono text-[11px] font-medium uppercase tracking-[0.1em] text-ink-2">
									{column.label}
								</span>
								<Show when={Object.hasOwn(column, "sort")}>
									<TableSorter sort={column.sort} />
								</Show>
							</div>
						</th>
					)}
				</For>
			</tr>
		</thead>
	);
}

function ExpandedRowContent(props: {
	isExpanded: boolean;
	colSpan: number;
	renderMode?: TableExpandRenderMode;
	children: JSX.Element;
}) {
	const mode = () => props.renderMode ?? "wrapped";
	return (
		<Show when={props.isExpanded}>
			<Show when={mode() === "wrapped"} fallback={<>{props.children}</>}>
				<tr class="block border-t border-line bg-paper md:table-row">
					<td colspan={props.colSpan} class="block overflow-hidden p-0 md:table-cell">
						<div class="shared-expanded-row-panel">{props.children}</div>
					</td>
				</tr>
			</Show>
		</Show>
	);
}

function TableBody<RecordType extends InitRecordType>(props: {
	columns: TableColumn<RecordType>[];
	dataSource: RecordType[];
	tableId: string;
	isLoading?: boolean;
	onRowClick?: (record: RecordType) => void;
	rowClass?: (record: RecordType) => string | undefined;
	mobileRowRender?: (record: RecordType) => JSX.Element;
	emptyText?: string;
	size: TableSizeType;
	expandable?: TableExpandable<RecordType>;
	loadingRowCount?: number;
}) {
	const hasExpandable = () => !!props.expandable;
	const renderMode = () => props.expandable?.renderMode ?? "wrapped";
	const [expandedKeys, setExpandedKeys] = createSignal<Set<string | number>>(
		new Set(props.expandable?.defaultExpandedRowKeys ?? []),
	);
	const totalColSpan = () => props.columns.length + (hasExpandable() ? 1 : 0);

	const toggleExpand = (record: RecordType, e: MouseEvent) => {
		e.stopPropagation();
		setExpandedKeys((prev) => {
			const next = new Set(prev);
			const expanded = !next.has(record.key);
			if (expanded) next.add(record.key);
			else next.delete(record.key);
			props.expandable?.onExpand?.(expanded, record);
			return next;
		});
	};

	return (
		<tbody id={`${props.tableId}-body`} class="block divide-y divide-line md:table-row-group">
			<Show when={!props.isLoading && props.dataSource.length === 0}>
				<tr class="block bg-surface text-center md:table-row">
					<td colspan={totalColSpan()} class="block md:table-cell">
						<EmptyData class="py-14" text={props.emptyText ?? "No data"} />
					</td>
				</tr>
			</Show>

			<Show when={props.isLoading}>
				<For each={Array.from({ length: props.loadingRowCount ?? 5 })}>
					{() => (
						<tr class="block bg-surface px-4 py-2.5 md:table-row md:px-0 md:py-0">
							<Show when={hasExpandable()}>
								<td
									class={classNames(
										"block w-full px-0 py-1.5 text-center md:table-cell md:w-10",
										tableBodyMapSize[props.size],
									)}
								>
									<Skeleton class="h-4 w-4 mx-auto" />
								</td>
							</Show>
							<For each={props.columns}>
								{(column) => (
									<td
										class={classNames(
											"block px-0 py-1.5 md:table-cell",
											tableBodyMapSize[props.size],
											column.class,
										)}
									>
										<Skeleton class="h-4 w-full" />
									</td>
								)}
							</For>
						</tr>
					)}
				</For>
			</Show>

			<Show when={!props.isLoading}>
				<For each={props.dataSource}>
					{(record) => {
						const isExpandable = () =>
							hasExpandable() &&
							(props.expandable!.rowExpandable ? props.expandable!.rowExpandable(record) : true);
						const isExpanded = () => expandedKeys().has(record.key);
						return (
							<>
								<tr
									data-row="main"
									class={classNames(
										"block bg-surface px-4 py-2.5 text-sm transition-colors hover:bg-paper-subtle/55 md:table-row md:px-0 md:py-0",
										{ "cursor-pointer": !!props.onRowClick },
										props.rowClass?.(record),
									)}
									onClick={(e) => {
										e.stopPropagation();
										props.onRowClick?.(record);
									}}
								>
									<Show when={hasExpandable()}>
										<td
											class={classNames(
												"block px-0 py-1.5 text-right text-ink-3 md:table-cell md:w-10 md:text-center",
												tableBodyMapSize[props.size],
												{ "cursor-pointer": isExpandable() },
											)}
											onClick={(e) => {
												if (isExpandable()) toggleExpand(record, e);
											}}
										>
											<Show when={isExpandable()}>
												<ChevronRightIcon
													class={classNames(
														"ml-auto mr-0 h-4 w-4 text-ink-2 transition-transform duration-200 ease-in-out md:mx-auto",
														{ "rotate-90": isExpanded() },
													)}
												/>
											</Show>
										</td>
									</Show>
									<Show when={props.mobileRowRender}>
										{(renderMobileRow) => (
											<td colspan={totalColSpan()} class="block px-0 py-0 md:hidden">
												{renderMobileRow()(record)}
											</td>
										)}
									</Show>
									<For each={props.columns}>
										{(column) => (
											<td
												class={classNames(
													props.mobileRowRender
														? "hidden px-0 py-1.5 align-top text-ink md:table-cell md:align-middle"
														: "block px-0 py-1.5 align-top text-ink md:table-cell md:align-middle",
													tableBodyMapSize[props.size],
													column.class,
												)}
											>
												<Show when={column.label !== ""}>
													<span class="mb-1 block font-mono text-[10px] uppercase tracking-[0.12em] text-ink-3 md:hidden">
														{column.label}
													</span>
												</Show>
												<div class="min-w-0">
													{column.render
														? column.render(record)
														: formatCellValue(column.fnDataIndex(record))}
												</div>
											</td>
										)}
									</For>
								</tr>
								<Show when={isExpandable()}>
									<ExpandedRowContent
										isExpanded={isExpanded()}
										colSpan={totalColSpan()}
										renderMode={renderMode()}
									>
										{props.expandable!.expandedRowRender(record)}
									</ExpandedRowContent>
								</Show>
							</>
						);
					}}
				</For>
			</Show>
		</tbody>
	);
}

/**
 * Editorial Paper & Ink data table with column definitions, optional sorting/expansion,
 * skeleton loading rows, EmptyData state, and an integrated Pagination footer.
 */
export function Table<RecordType extends InitRecordType>(props: TableProps<RecordType>) {
	const size = () => props.size ?? "middle";
	return (
		<div
			ref={props.ref}
			class="overflow-hidden rounded-[2px] border border-line-strong bg-surface"
		>
			<div class="max-w-full w-full overflow-x-auto">
				<table class={classNames("block w-full table-auto border-collapse md:table", props.class)}>
					<TableHeader
						columns={props.columns}
						tableId={props.tableId}
						size={size()}
						hasExpandable={!!props.expandable}
					/>
					<TableBody
						columns={props.columns}
						dataSource={props.dataSource}
						tableId={props.tableId}
						isLoading={props.isLoading}
						onRowClick={props.onRowClick}
						rowClass={props.rowClass}
						mobileRowRender={props.mobileRowRender}
						emptyText={props.emptyText}
						size={size()}
						expandable={props.expandable}
						loadingRowCount={props.loadingRowCount}
					/>
				</table>
			</div>
			<Show when={props.pagination && props.pagination.total > 0}>
				<Pagination
					{...props.pagination!}
					name={`${props.tableId}-pagination`}
					class="border-t border-line bg-paper/75 px-4 py-3"
				/>
			</Show>
		</div>
	);
}
