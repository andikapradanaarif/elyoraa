import classNames from "classnames";
import type { JSX } from "@solidjs/web";

type TextProps = {
	children?: JSX.Element;
	class?: string;
	id?: string;
};

/** Small helper text — captions, hints, field messages. */
export function Caption(props: TextProps) {
	return <p class={classNames("text-ink text-xs leading-5", props.class)}>{props.children}</p>;
}

/** Default body text. */
export function Paragraph(props: TextProps) {
	return <p class={classNames("text-ink text-sm leading-6", props.class)}>{props.children}</p>;
}

/** Section/dialog heading. */
export function Subtitle(props: TextProps) {
	return (
		<h3 id={props.id} class={classNames("text-ink text-base font-medium leading-7", props.class)}>
			{props.children}
		</h3>
	);
}
