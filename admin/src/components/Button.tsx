import classNames from "classnames";
import type { JSX } from "@solidjs/web";
import LoadingDots from "./LoadingDots";
import { createRipple } from "../utils/ripple";

export type ButtonVariant = "filled" | "outlined" | "text";
export type ButtonColor = "primary" | "danger" | "other" | "custom";
export type ButtonSize = "sm" | "md" | "lg";

export type ButtonProps = {
	type?: "submit" | "reset" | "button";
	variant?: ButtonVariant;
	color?: ButtonColor;
	/** Extra classes appended after the variant classes; only guaranteed to take effect with color="custom". */
	colorClass?: string;
	class?: string;
	onClick?: (event: MouseEvent & { currentTarget: HTMLButtonElement }) => void;
	disabled?: boolean;
	isLoading?: boolean;
	form?: string;
	size?: ButtonSize;
	icon?: JSX.Element;
	iconPosition?: "left" | "right";
	rounded?: "none" | "md" | "lg";
	children?: JSX.Element;
};

export function Button(props: ButtonProps) {
	let buttonRef: HTMLButtonElement | undefined;

	const variant = () => props.variant ?? "filled";
	const color = () => props.color ?? "primary";
	const size = () => props.size ?? "md";
	const iconPosition = () => props.iconPosition ?? "left";

	const handleClick = (event: MouseEvent & { currentTarget: HTMLButtonElement }) => {
		if (props.disabled || props.isLoading) return;
		if (buttonRef) {
			createRipple(buttonRef, { clientX: event.clientX, clientY: event.clientY });
		}
		props.onClick?.(event);
	};

	const roundedClass = () =>
		({ md: "rounded-[2px]", lg: "rounded-full", none: "rounded-none" })[props.rounded ?? "md"];

	return (
		<button
			type={props.type ?? "button"}
			ref={(el) => (buttonRef = el)}
			class={classNames(
				"group relative inline-flex justify-center items-center overflow-hidden border font-medium focus:outline-none focus-visible:ring-1 focus-visible:ring-ink focus-visible:ring-offset-1 cursor-pointer transition-colors duration-150",
				buttonStyling(variant(), color()),
				disabledStyling(variant()),
				props.isLoading && loadingStyling,
				buttonSize(variant(), size()),
				roundedClass(),
				props.class,
				props.colorClass,
			)}
			onClick={handleClick}
			disabled={props.disabled}
			form={props.form}
		>
			{props.icon && iconPosition() === "left" ? (
				<span class="mr-1.5 inline-flex items-center">{props.icon}</span>
			) : null}

			{props.children}

			{props.icon && iconPosition() === "right" ? (
				<span class="ml-1.5 inline-flex items-center">{props.icon}</span>
			) : null}

			{props.isLoading && variant() !== "text" ? (
				<span class="ml-2 inline-flex items-center">
					<LoadingDots
						class="w-4 h-4"
						colorClass={
							color() === "custom"
								? "text-inherit"
								: variant() === "filled"
									? color() === "primary"
										? "text-on-primary"
										: "text-white"
									: variant() === "outlined" && color() === "danger"
										? "text-danger-500"
										: "text-ink"
						}
					/>
				</span>
			) : null}
		</button>
	);
}

const buttonStyling = (variant: ButtonVariant, color: ButtonColor): string => {
	switch (variant) {
		case "filled":
			switch (color) {
				case "primary":
					return "text-on-primary bg-primary-500 border-primary-500 hover:bg-primary-600 hover:border-primary-600";
				case "danger":
					return "text-white bg-danger-500 border-danger-500 hover:bg-danger-600 hover:border-danger-600";
				default:
					return "border-transparent";
			}
		case "outlined":
			switch (color) {
				case "primary":
					return "border-line-strong text-ink bg-surface hover:border-ink hover:bg-surface-alt";
				case "danger":
					return "border-danger-400 text-danger-600 bg-transparent hover:bg-danger-50 hover:border-danger-500";
				default:
					return "border-transparent bg-transparent";
			}
		case "text":
			switch (color) {
				case "primary":
					return "text-ink-2 bg-transparent hover:text-ink border-transparent p-0";
				case "danger":
					return "text-danger-500 bg-transparent hover:text-danger-700 border-transparent p-0";
				default:
					return "border-transparent p-0";
			}
		default:
			return "";
	}
};

const buttonSize = (variant: ButtonVariant, size: ButtonSize): string => {
	if (variant === "text") {
		switch (size) {
			case "sm":
				return "font-normal text-xs";
			case "md":
				return "font-normal text-sm";
			case "lg":
				return "font-normal text-base";
			default:
				return "";
		}
	}

	switch (size) {
		case "sm":
			return "py-1.5 px-3 text-xs";
		case "md":
			return "py-2 px-4 text-sm";
		case "lg":
			return "py-2.5 px-5 text-sm";
		default:
			return "";
	}
};

const disabledCommonStyling =
	"disabled:cursor-not-allowed disabled:hover:!opacity-100 disabled:!border-line";

const disabledStyling = (variant: ButtonVariant): string => {
	if (variant === "text") {
		return "disabled:!text-ink-3 disabled:!bg-transparent disabled:cursor-not-allowed disabled:!border-transparent";
	}
	return `disabled:!bg-neutral-300 disabled:!text-ink-3 ${disabledCommonStyling}`;
};

const loadingStyling = "opacity-80 cursor-not-allowed pointer-events-none";

export default Button;
