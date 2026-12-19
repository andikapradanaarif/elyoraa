import { render } from "@solidjs/web";
import "./index.css";
import App from "./App";

const root = document.getElementById("app");
if (!root) {
	throw new Error("#app mount element missing");
}

render(() => <App />, root);
