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
			// dedicated internal console listener so bearer auth and CORS stay
			// simple. Override when ADMIN_PORT is customized locally.
			"/admin/api": {
				target: process.env.ADMIN_API_TARGET ?? "http://localhost:8081",
				changeOrigin: true,
			},
		},
	},
});
