import { Portal } from "@solidjs/web";
import classNames from "classnames";
import { createEffect, createMemo, createSignal, createUniqueId, For, Show } from "solid-js";
import type { FieldProps } from "./Input";
import { Caption } from "./text";

export type SelectOption = {
	value: string;
	label: string;
	/** Optional secondary helper text rendered below the option label in the menu. */
	description?: string;
	/** Optional compact mono badge shown beside the label (e.g. EN / ID). */
	badge?: string;
	disabled?: boolean;
};

export type SelectProps = FieldProps & {
	options: SelectOption[];
	value?: string;
	onChange?: (value: string) => void;
	placeholder?: string;
	/** Enables an inline search input inside the dropdown panel. */
	searchable?: boolean;
	searchPlaceholder?: string;
	/** Shows a clear button when a non-empty value is selected. */
	clearable?: boolean;
	emptyText?: string;
	size?: "sm" | "md";
	ref?: (el: HTMLButtonElement) => void;
};

type MenuPosition = {
	top: number;
	left: number;
	width: number;
	maxHeight: number;
	placement: "bottom" | "top";
};

/**
 * Custom accessible Paper & Ink popover Select control.
 * Supports keyboard navigation (ArrowUp/Down, Home/End, Enter/Space, Escape),
 * viewport-aware Portal positioning, optional search filtering, and option metadata.
 */
export function Select(props: SelectProps) {
	const uid = createUniqueId();
	const direction = () => props.direction ?? "column";
	const size = () => props.size ?? "md";
	const triggerId = () => props.id ?? props.name ?? `story-select-${uid}`;
	const listboxId = `story-select-list-${uid}`;

	const [open, setOpen] = createSignal(false);
	const [query, setQuery] = createSignal("");
	const [activeIndex, setActiveIndex] = createSignal(-1);
	const [pos, setPos] = createSignal<MenuPosition>({
		top: 0,
		left: 0,
		width: 200,
		maxHeight: 260,
		placement: "bottom",
	});

	let triggerRef: HTMLButtonElement | undefined;
	let menuRef: HTMLDivElement | undefined;
	let searchRef: HTMLInputElement | undefined;

	const currentValue = () => props.value ?? "";

	// Include a selectable blank option when placeholder is passed without an explicit empty option.
	const normalizedOptions = createMemo<SelectOption[]>(() => {
		const opts = props.options;
		if (
			props.placeholder !== undefined &&
			!props.required &&
			!opts.some((opt) => opt.value === "")
		) {
			return [{ value: "", label: props.placeholder }, ...opts];
		}
		return opts;
	});

	const filteredOptions = createMemo<SelectOption[]>(() => {
		const q = query().trim().toLowerCase();
		const list = normalizedOptions();
		if (!q) return list;
		return list.filter(
			(opt) =>
				opt.label.toLowerCase().includes(q) ||
				(opt.description?.toLowerCase().includes(q) ?? false) ||
				(opt.badge?.toLowerCase().includes(q) ?? false),
		);
	});

	const selectedOption = createMemo(() =>
		props.options.find((opt) => opt.value === currentValue()),
	);

	function updatePosition() {
		if (!triggerRef) return;
		const rect = triggerRef.getBoundingClientRect();
		const margin = 8;
		const gap = 4;
		const spaceBelow = window.innerHeight - rect.bottom - margin - gap;
		const spaceAbove = rect.top - margin - gap;
		const desired = 280;
		const flipUp = spaceBelow < 180 && spaceAbove > spaceBelow;
		const maxHeight = Math.max(120, Math.min(desired, flipUp ? spaceAbove : spaceBelow));
		const width = Math.max(rect.width, 160);
		const maxLeft = Math.max(margin, window.innerWidth - width - margin);
		const left = Math.min(Math.max(margin, rect.left), maxLeft);

		setPos({
			top: flipUp ? rect.top - gap : rect.bottom + gap,
			left,
			width,
			maxHeight,
			placement: flipUp ? "top" : "bottom",
		});
	}

	function firstEnabledIndex(list: SelectOption[], preferredValue?: string): number {
		if (preferredValue !== undefined) {
			const idx = list.findIndex((o) => !o.disabled && o.value === preferredValue);
			if (idx >= 0) return idx;
		}
		return list.findIndex((o) => !o.disabled);
	}

	function openMenu() {
		if (props.disabled) return;
		setQuery("");
		updatePosition();
		setOpen(true);
		setActiveIndex(firstEnabledIndex(normalizedOptions(), currentValue()));
		if (props.searchable) {
			queueMicrotask(() => searchRef?.focus());
		}
	}

	function closeMenu(returnFocus = false) {
		setOpen(false);
		setQuery("");
		if (returnFocus) {
			triggerRef?.focus();
		}
	}

	function selectOption(opt: SelectOption) {
		if (opt.disabled) return;
		props.onChange?.(opt.value);
		closeMenu(true);
	}

	function moveActive(delta: 1 | -1) {
		const list = filteredOptions();
		if (list.length === 0) return;
		let idx = activeIndex();
		for (let step = 0; step < list.length; step += 1) {
			idx = (idx + delta + list.length) % list.length;
			if (!list[idx].disabled) {
				setActiveIndex(idx);
				return;
			}
		}
	}

	function handleKeyDown(event: KeyboardEvent) {
		if (props.disabled) return;
		if (!open()) {
			if (event.key === "ArrowDown" || event.key === "ArrowUp" || event.key === "Enter" || event.key === " ") {
				event.preventDefault();
				openMenu();
			}
			return;
		}
		switch (event.key) {
			case "ArrowDown":
				event.preventDefault();
				moveActive(1);
				break;
			case "ArrowUp":
				event.preventDefault();
				moveActive(-1);
				break;
			case "Home":
				event.preventDefault();
				setActiveIndex(firstEnabledIndex(filteredOptions()));
				break;
			case "End": {
				event.preventDefault();
				const list = filteredOptions();
				for (let i = list.length - 1; i >= 0; i -= 1) {
					if (!list[i].disabled) {
						setActiveIndex(i);
						break;
					}
				}
				break;
			}
			case "Enter": {
				event.preventDefault();
				const item = filteredOptions()[activeIndex()];
				if (item && !item.disabled) selectOption(item);
				break;
			}
			case "Escape":
				event.preventDefault();
				closeMenu(true);
				break;
			case "Tab":
				closeMenu(false);
				break;
		}
	}

	// Keep highlight valid when search query filters options.
	createEffect(
		() => filteredOptions(),
		(list) => {
			if (!open()) return;
			const cur = activeIndex();
			if (cur < 0 || cur >= list.length || list[cur]?.disabled) {
				setActiveIndex(firstEnabledIndex(list, currentValue()));
			}
		},
	);

	// Close on outside click and reposition on resize/scroll while open.
	createEffect(
		() => open(),
		(isOpen) => {
			if (!isOpen) return;

			const onPointerDown = (event: MouseEvent) => {
				const target = event.target as Node | null;
				if (!target) return;
				if (triggerRef?.contains(target) || menuRef?.contains(target)) return;
				closeMenu(false);
			};

			const onViewportChange = (event: Event) => {
				const target = event.target as Node | null;
				if (target && menuRef?.contains(target)) return;
				updatePosition();
			};

			document.addEventListener("mousedown", onPointerDown);
			window.addEventListener("resize", onViewportChange);
			window.addEventListener("scroll", onViewportChange, true);
			return () => {
				document.removeEventListener("mousedown", onPointerDown);
				window.removeEventListener("resize", onViewportChange);
				window.removeEventListener("scroll", onViewportChange, true);
			};
		},
	);

	return (
		<div
			class={classNames(
				"flex",
				props.wrapperClass,
				direction() === "row" ? "flex-row gap-4" : "flex-col",
			)}
		>
			<Show when={props.label}>
				<label
					for={triggerId()}
					class={classNames(
						"block text-ink-body font-medium",
						direction() === "row"
							? "flex items-center flex-shrink-0 w-32 text-sm h-9.5"
							: "text-[13px] mb-1.5",
					)}
				>
					{props.required ? <span class="text-danger-500 mr-1">*</span> : null}
					{props.label}
				</label>
			</Show>

			<div class={direction() === "row" ? "flex-1" : ""}>
				<Show when={props.name}>
					<input type="hidden" name={props.name} value={currentValue()} />
				</Show>

				<div class="relative flex items-center">
					<button
						ref={(el) => {
							triggerRef = el;
							props.ref?.(el);
						}}
						id={triggerId()}
						type="button"
						role="combobox"
						aria-haspopup="listbox"
						aria-expanded={open() ? "true" : "false"}
						aria-controls={listboxId}
						aria-invalid={props.error ? "true" : undefined}
						disabled={props.disabled}
						onClick={() => {
							if (open()) closeMenu(false);
							else openMenu();
						}}
						onKeyDown={handleKeyDown}
						class={classNames(
							"flex w-full items-center justify-between gap-2 border rounded-[2px] text-left transition-colors focus:outline-none",
							size() === "sm" ? "h-8.5 px-2.5 text-xs" : "h-10 px-3 text-sm",
							props.disabled
								? "border-line bg-surface-alt cursor-not-allowed text-ink-3"
								: open()
									? "border-ink bg-white dark:bg-surface text-ink ring-2 ring-ink/10 cursor-pointer"
									: "border-line-strong bg-white dark:bg-surface text-ink hover:border-ink/55 focus:border-ink focus:ring-2 focus:ring-ink/10 cursor-pointer",
							props.error && "border-danger-500 focus:border-danger-500",
							props.success && "border-success-600 focus:border-success-600",
							props.class,
						)}
					>
						<span class="flex min-w-0 flex-1 items-center gap-2 truncate">
							<Show
								when={selectedOption()}
								fallback={
									<span class="truncate text-ink-3">
										{props.placeholder ?? "Select…"}
									</span>
								}
							>
								{(opt) => (
									<>
										<Show when={opt().badge}>
											<span class="shrink-0 border border-line-strong bg-surface-alt px-1.5 py-0.5 font-mono text-[10px] uppercase tracking-wider text-ink-2">
												{opt().badge}
											</span>
										</Show>
										<span class="truncate font-normal text-ink">{opt().label}</span>
									</>
								)}
							</Show>
						</span>

						<span class="flex shrink-0 items-center gap-1.5 text-ink-3">
							<Show when={props.clearable && currentValue() !== "" && !props.disabled}>
								<span
									role="button"
									tabindex={-1}
									aria-label="Clear selection"
									onClick={(e) => {
										e.stopPropagation();
										props.onChange?.("");
									}}
									class="inline-flex h-4 w-4 items-center justify-center text-ink-3 hover:text-ink transition-colors"
								>
									<svg class="h-3.5 w-3.5" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
										<path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12" />
									</svg>
								</span>
							</Show>
							<svg
								class={classNames(
									"h-4 w-4 transition-transform duration-150",
									open() && "rotate-180 text-ink",
								)}
								fill="none"
								stroke="currentColor"
								viewBox="0 0 24 24"
								aria-hidden="true"
							>
								<path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.75" d="M19 9l-7 7-7-7" />
							</svg>
						</span>
					</button>
				</div>

				<Show when={open()}>
					<Portal>
						<div
							ref={(el) => (menuRef = el)}
							id={listboxId}
							role="listbox"
							style={{
								position: "fixed",
								top: `${pos().top}px`,
								left: `${pos().left}px`,
								width: `${pos().width}px`,
								transform: pos().placement === "top" ? "translateY(-100%)" : undefined,
							}}
							class="z-50 overflow-hidden rounded-[2px] border border-ink/30 bg-surface shadow-[0_12px_32px_-12px_rgba(17,17,16,0.18)]"
						>
							<Show when={props.searchable}>
								<div class="border-b border-line bg-paper/70 p-2">
									<input
										ref={(el) => (searchRef = el)}
										type="text"
										value={query()}
										onInput={(e) => setQuery(e.currentTarget.value)}
										onKeyDown={handleKeyDown}
										placeholder={props.searchPlaceholder ?? "Filter options…"}
										class="w-full rounded-[2px] border border-line-strong bg-surface px-2.5 py-1.5 text-xs text-ink placeholder:text-ink-3 focus:border-ink focus:outline-none"
									/>
								</div>
							</Show>

							<div
								class="overflow-y-auto py-1"
								style={{ "max-height": `${pos().maxHeight}px` }}
							>
								<Show
									when={filteredOptions().length > 0}
									fallback={
										<div class="px-3 py-4 text-center font-mono text-xs text-ink-3">
											{props.emptyText ?? "No matching options"}
										</div>
									}
								>
									<For each={filteredOptions()}>
										{(opt, index) => {
											const isSelected = () => opt.value === currentValue();
											const isActive = () => index() === activeIndex();
											return (
												<button
													type="button"
													role="option"
													aria-selected={isSelected() ? "true" : "false"}
													disabled={opt.disabled}
													onMouseEnter={() => {
														if (!opt.disabled) setActiveIndex(index());
													}}
													onClick={() => selectOption(opt)}
													class={classNames(
														"flex w-full items-start justify-between gap-2 px-3 py-2 text-left text-sm transition-colors",
														opt.disabled
															? "cursor-not-allowed text-ink-3/60"
															: isSelected()
																? "bg-paper-subtle text-ink font-medium cursor-pointer"
																: isActive()
																	? "bg-paper-subtle/70 text-ink cursor-pointer"
																	: "text-ink-body hover:bg-paper-subtle/70 cursor-pointer",
													)}
												>
													<span class="min-w-0 flex-1">
														<span class="flex items-center gap-2">
															<Show when={opt.badge}>
																<span class="shrink-0 border border-line-strong bg-surface px-1.5 py-0.5 font-mono text-[10px] uppercase tracking-wider text-ink-2">
																	{opt.badge}
																</span>
															</Show>
															<span class={classNames("truncate", opt.value === "" && "text-ink-3")}>
																{opt.label}
															</span>
														</span>
														<Show when={opt.description}>
															<span class="mt-0.5 block text-xs font-normal text-ink-3">
																{opt.description}
															</span>
														</Show>
													</span>
													<Show when={isSelected()}>
														<svg
															class="mt-0.5 h-4 w-4 shrink-0 text-ink"
															viewBox="0 0 24 24"
															fill="none"
															stroke="currentColor"
															stroke-width="2"
															aria-hidden="true"
														>
															<path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7" />
														</svg>
													</Show>
												</button>
											);
										}}
									</For>
								</Show>
							</div>
						</div>
					</Portal>
				</Show>

				<Show when={props.message}>
					<Caption class="text-ink-3 mt-1">{props.message}</Caption>
				</Show>
				<Show when={typeof props.error === "string" && props.error}>
					<Caption class="text-danger-500 mt-1">{props.error}</Caption>
				</Show>
				<Show when={props.success}>
					<Caption class="text-success-700 dark:text-success-400 mt-1">{props.success}</Caption>
				</Show>
			</div>
		</div>
	);
}

export default Select;
