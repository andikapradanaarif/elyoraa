import classNames from "classnames";
import type { JSX } from "@solidjs/web";
import { Show } from "solid-js";
import { Caption } from "./text";
import LoadingDots from "./LoadingDots";

/** Shared props for field-shell components (Input, TextAreaInput, Select). */
export type FieldProps = {
	label?: JSX.Element;
	name?: string;
	id?: string;
	required?: boolean;
	disabled?: boolean;
	/** Helper text under the field. */
	message?: JSX.Element;
	/** Truthy shows the error ring; a string renders as error text. */
	error?: boolean | string;
	success?: boolean | string;
	/** "row" puts the label beside the field; "column" above it. */
	direction?: "column" | "row";
	wrapperClass?: string;
	class?: string;
};

export type InputProps = FieldProps & {
	placeholder?: string;
	type?: string;
	value?: string;
	onInput?: (event: InputEvent & { currentTarget: HTMLInputElement }) => void;
	onChange?: (event: Event & { currentTarget: HTMLInputElement }) => void;
	onClick?: (event: MouseEvent & { currentTarget: HTMLInputElement }) => void;
	onBlur?: (event: FocusEvent & { currentTarget: HTMLInputElement }) => void;
	onFocus?: (event: FocusEvent & { currentTarget: HTMLInputElement }) => void;
	onKeyDown?: (event: KeyboardEvent & { currentTarget: HTMLInputElement }) => void;
	autoComplete?: string;
	isLoading?: boolean;
	ariaLabel?: string;
	ariaLabelledBy?: string;
	prefixIcon?: JSX.Element;
	suffixIcon?: JSX.Element;
	onPrefixIconClick?: () => void;
	onSuffixIconClick?: () => void;
	step?: string | number;
	min?: string | number;
	max?: string | number;
	maxLength?: number;
	inputMode?: "none" | "text" | "decimal" | "numeric" | "tel" | "search" | "email" | "url";
	ref?: (el: HTMLInputElement) => void;
};

export function Input(props: InputProps) {
	const direction = () => props.direction ?? "column";
	const inputId = () => props.id ?? props.name;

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
					for={inputId()}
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
				<div class="relative flex items-center">
					<input
						ref={props.ref}
						id={inputId()}
						name={props.name}
						aria-label={props.ariaLabelledBy ? undefined : props.ariaLabel}
						aria-labelledby={props.ariaLabelledBy || undefined}
						aria-invalid={props.error ? "true" : undefined}
						type={props.type}
						autocomplete={props.autoComplete}
						required={props.required}
						value={props.value ?? ""}
						onInput={props.onInput}
						onChange={props.onChange}
						onClick={props.onClick}
						onBlur={props.onBlur}
						onFocus={props.onFocus}
						onKeyDown={props.onKeyDown}
						disabled={props.disabled}
						placeholder={props.placeholder}
						class={classNames(
							"appearance-none block w-full h-10 px-3 py-2 border border-line-strong rounded-[2px] placeholder:text-ink-3/85 focus:outline-none focus:ring-2 focus:ring-ink/10 hover:border-ink/55 focus:border-ink text-sm transition-colors",
							props.disabled
								? "bg-surface-alt cursor-not-allowed text-ink-2"
								: "bg-white dark:bg-surface text-ink",
							props.suffixIcon || props.isLoading ? "pr-10" : "",
							props.suffixIcon && props.isLoading ? "pr-16" : "",
							props.prefixIcon ? "pl-9" : "",
							props.error && "border-danger-500 focus:border-danger-500",
							props.success && "border-success-600 focus:border-success-600",
							props.class,
						)}
						step={props.step}
						min={props.min}
						max={props.max}
						maxlength={props.maxLength}
						inputmode={props.inputMode}
					/>

					<Show when={props.prefixIcon}>
						<span
							onClick={() => {
								if (!props.disabled) props.onPrefixIconClick?.();
							}}
							class={classNames(
								"absolute left-3 inline-flex items-center text-ink-3",
								props.disabled || !props.onPrefixIconClick
									? "cursor-not-allowed pointer-events-none"
									: "cursor-pointer",
							)}
						>
							{props.prefixIcon}
						</span>
					</Show>

					<Show when={props.isLoading}>
						<span
							class={classNames(
								"absolute",
								props.suffixIcon ? "right-10" : "right-4",
								"inline-flex items-center justify-center text-ink-3",
							)}
						>
							<LoadingDots class="w-4 h-4" />
						</span>
					</Show>
					<Show when={props.suffixIcon}>
						<span
							onClick={() => {
								if (!props.disabled) props.onSuffixIconClick?.();
							}}
							class={classNames(
								"absolute right-4 inline-flex items-center text-ink-3",
								props.disabled || !props.onSuffixIconClick
									? "cursor-not-allowed pointer-events-none"
									: "cursor-pointer",
							)}
						>
							{props.suffixIcon}
						</span>
					</Show>
				</div>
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

export default Input;
