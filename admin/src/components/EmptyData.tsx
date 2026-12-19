import classNames from "classnames";
import type { JSX } from "@solidjs/web";

export type EmptyDataProps = {
	text?: string;
	children?: JSX.Element;
	class?: string;
};

/** Centered "no data" placeholder with optional custom content above the text. */
export function EmptyData(props: EmptyDataProps) {
	return (
		<div class={classNames("flex flex-col items-center justify-center", props.class)}>
			{props.children}
			<p class={classNames("text-ink-3 text-sm text-center", props.children && "mt-4")}>
				{props.text ?? "No data yet"}
			</p>
		</div>
	);
}

export default EmptyData;
