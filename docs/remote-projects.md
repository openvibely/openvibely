# Run a project on a remote server

Connect the server in **Servers**, then open **New Task** for your project and choose **Add to server**. Select the server and click **Clone and select server**. OpenVibely creates the project and clones its repository on that server, then selects it for your task without clearing your draft. An existing accessible copy is reused.

The remote account must be an organization admin to create the copy. Cloning uses the destination server's configured GitHub connection or Git credentials. GitHub Enterprise repositories require the destination's GitHub API endpoint to be configured, as with ordinary project imports.

This clones the published repository's default branch. Unpushed commits, uncommitted changes, ignored files, project settings and existing task conversations are not transferred. Projects without a Git remote must add one and publish their code first.

If cloning fails, the dialog shows the error and keeps the draft so you can retry. Local services must be enabled on the destination server.
