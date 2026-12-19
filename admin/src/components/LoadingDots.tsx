import classNames from "classnames";

export type LoadingDotsProps = {
	class?: string;
	/** Replaces the default `text-ink` spinner color when provided. */
	colorClass?: string;
};

/** Three-dot bounce loader; color comes from `currentColor`. */
export function LoadingDots(props: LoadingDotsProps) {
	return (
		<div class={classNames(props.colorClass ?? "text-ink", props.class ?? "w-5 h-5")}>
			<svg width="100%" height="100%" viewBox="0 0 24 24" xmlns="http://www.w3.org/2000/svg" aria-hidden="true">
				<style>{`
					.shared-dot1, .shared-dot2, .shared-dot3 {
						animation: sharedDotsBounce 0.8s infinite ease-in-out both;
						fill: currentColor;
					}
					.shared-dot1 { animation-delay: -0.16s; }
					.shared-dot2 { animation-delay: -0.08s; }
					@keyframes sharedDotsBounce {
						0%, 80%, 100% { transform: translateY(0); }
						45% { transform: translateY(-5px); }
					}
				`}</style>
				<circle class="shared-dot1" cx="4" cy="12" r="3" />
				<circle class="shared-dot2" cx="12" cy="12" r="3" />
				<circle class="shared-dot3" cx="20" cy="12" r="3" />
			</svg>
		</div>
	);
}

export default LoadingDots;
