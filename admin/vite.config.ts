import { fileURLToPath, URL } from "node:url";
import solid from "@solidjs/vite-plugin";
import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "vite";

export default defineConfig({
	plugins: [solid(), tailwindcss()],
	resolve: {
		alias: {
			"@": fileURLToPath(new URL("./src", import.meta.url)),
		},
	},
	server: {
		port: 3000,
		proxy: {
			// Dev convenience: same-origin /admin/api requests forward to the
			// Go server so bearer auth and CORS stay simple.
			"/admin/api": {
				target: "http://localhost:8080",
				changeOrigin: true,
			},
		},
	},
});
