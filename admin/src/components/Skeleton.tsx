import classNames from "classnames";
import type { JSX } from "@solidjs/web";

export type SkeletonProps = JSX.HTMLAttributes<HTMLDivElement>;

export function Skeleton(props: SkeletonProps) {
	return (
		<div
			{...props}
			aria-hidden="true"
			class={classNames("animate-pulse rounded-[2px] bg-neutral-200 dark:bg-neutral-800", props.class)}
		/>
	);
}
