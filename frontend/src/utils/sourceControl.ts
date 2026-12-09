export function scmHost(url: string) {
  return URL.canParse(url) ? new URL(url).host : "Unknown host";
}

export function githubAppName(app: { display_name?: string; app_id: string }) {
  return app.display_name || `App ${app.app_id}`;
}
