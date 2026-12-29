import { createRouter, defineRoute, defineRoutes, useNavigate } from "@solidjs/router";
import { onSettled } from "solid-js";
import AppShell from "@/features/layout/AppShell";
import ActivityPage from "@/routes/activity";
import JobsPage from "@/routes/jobs";
import LoginPage from "@/routes/login";
import MembersPage from "@/routes/members";
import ProjectsPage from "@/routes/projects";
import PublicationsPage from "@/routes/publications";
import RunsPage from "@/routes/runs";

function RedirectToJobs() {
	const navigate = useNavigate();
	onSettled(() => {
		navigate("/jobs", { replace: true });
	});
	return null;
}

const routes = defineRoutes([
	defineRoute({ path: "/login", component: LoginPage }),
	defineRoute({
		component: AppShell,
		children: [
			defineRoute({ path: "/", component: RedirectToJobs }),
			defineRoute({ path: "/jobs", component: JobsPage }),
			defineRoute({ path: "/projects", component: ProjectsPage }),
			defineRoute({ path: "/publications", component: PublicationsPage }),
			defineRoute({ path: "/runs", component: RunsPage }),
			defineRoute({ path: "/members", component: MembersPage }),
			defineRoute({ path: "/activity", component: ActivityPage }),
		],
	}),
]);

export const Router = createRouter({ routes });

export default function App() {
	return <Router>{(props) => props.children}</Router>;
}
