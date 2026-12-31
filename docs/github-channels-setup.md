# GitHub Channels Setup

This guide covers GitHub setup from `/channels`.

## What GitHub Channel Is For

GitHub channel settings give OpenVibely authenticated access to GitHub operations used by project/task workflows (for example private repo access, authenticated clone/push, and pull request flows).

Why this matters:

- Lets OpenVibely use app-managed credentials for private repositories.
- Enables authenticated Git operations and PR-related actions.
- Keeps credentials centralized in one place.
- Supports scheduled issue scans and forwarding PR feedback to tasks.

GitHub URL project creation can still clone through your local `git` CLI when no PAT or GitHub App token is configured. That fallback supports public repositories and private repositories your local Git environment can already access. Configure this channel when you want OpenVibely-managed credentials or PR workflows.

## Choose a connection for a project

Give each PAT or App installation a distinct connection name, even for two PATs with the same owner. Check the API endpoint, token owner or installation and repository access. **Default for new projects** only preselects a connection for future projects. It leaves existing projects unchanged.

In **Create Project** or **Edit Project**, check **GitHub Connection** and select the intended name explicitly. For a GitHub URL, verify access to the exact host and repository. If the canonical repository differs, confirm its current location before updating the URL. Check the same selection for Git, issues, PRs and automations. Review project **Channels → Permissions** for each supported action. A disabled selection needs attention before work can resume.

## Choose an Auth Mode

OpenVibely supports two GitHub auth modes in `/channels`:

1. `Personal Access Token (Recommended)`
2. `GitHub App (Advanced)`

PAT is the fastest setup for local/self-hosted usage.

## Option A: Personal Access Token (Recommended)

1. Open `/channels`.
2. Click `+ Add Channel` -> `GitHub`.
3. Enter a connection name and select `Personal Access Token (Recommended)`.
4. Paste your token in `GitHub Personal Access Token`.
5. Click `Save GitHub Settings`.

After save, the GitHub card should show connected/configured.

Why choose PAT:

- Quickest local setup.
- Least moving parts.
- Good default for single-user or self-hosted deployments.

## Option B: GitHub App (Advanced)

1. Open `/channels` and add/open `GitHub`.
2. Enter a connection name and select `GitHub App (Advanced)`.
3. Fill in these fields.
   - `GitHub App ID`
   - `GitHub App Slug`
   - `GitHub App Private Key (PEM)`
4. Enter the **Installation ID** of the installation that has repository access. Click **Save GitHub Settings**.

An existing deployment-wide App awaiting installation can still use **Connect** to complete its callback.

Why choose GitHub App:

- Better for centralized/cloud-style multi-user deployments.
- Uses installation-based auth model instead of user PATs.

## GitHub senders

Select a GitHub connection for the project. In **Channels → Permissions**, select the project and open **Inbound → GitHub → Senders**. Project owners and maintainers can manage senders for their own personal GitHub connections. They can select themselves under **Run as** or leave it blank. Only organization administrators can manage shared GitHub Apps, edit GitHub sender defaults or assign another user under **Run as**.

1. Choose **Access list**. Enter `alice` or `@alice` in **External ID** and click **Add**. OpenVibely looks up the account using the connection’s configured GitHub server and credentials.
2. To forward PR feedback with authentication enabled, choose the corresponding OpenVibely user under **Run as**. Check that the account belongs to that person before saving. The user needs permission to instruct the target task. Issue scanning alone needs no Run as selection.
3. Click **Done**, then **Save changes**. Both steps check the username, numeric ID and GitHub server against the identity verified on **Add** without contacting GitHub again. **Cancel** discards pending permissions and keeps the verified identity.

**Defaults** apply to GitHub connections in the selected project. **Accounts** lets you override the mode or list for a connection. **Use defaults** restores both. **Reset list to default** keeps the mode override. If you switch GitHub servers, verify senders on the new server by removing and re-adding them. OpenVibely groups verified user IDs by organization and GitHub server. Entering a username always triggers a fresh lookup because the account behind that name can change. Each project manages its own access and **Run as** mappings.

- **Off** blocks sender-based scans and incoming PR feedback.
- **Access list** permits only listed logins.
- **Allow all** accepts other logins for explicit assignee queries. Scheduled discovery still enumerates the configured list. With authentication enabled, PR feedback still requires an individual Run as mapping. With authentication disabled, any eligible PR commenter can submit feedback when forwarding is enabled.

Assigned-issue scans check the saved username and numeric ID together. If GitHub returns a different ID or omits it, the scan skips that issue. Older entries without a saved ID still use the username. Remove and re-add those senders to save their IDs.

Existing Authorized Users become the initial list. Existing verified mappings apply only in their original project. The first saved sender change gives the project its own policy. Saving unrelated actions leaves the original list in effect. Upgrading never enables Allow all.

GitHub Actions and Outbound repository permissions apply separately. PAT owners can still scan their own assigned issues directly. For an App, add the actual user or bot that receives assigned issues.

- Ordinary non-Automation GitHub issue tools may accept `repo_url` for an explicitly named repository. Automation-bound GitHub tools ignore model-supplied `repo_url` overrides and use only the selected project's configured GitHub repository URL, falling back to a GitHub remote in that project's local checkout when the URL is blank.
- Pull request tools remain tied to the current OpenVibely task/project because they publish task worktree branches through the configured GitHub token/API and persist task PR records.

For the visible scheduled-task pattern, see the [GitHub Autonomous SDLC User Guide](./github-autonomous-sdlc-user-guide.md).

## Card Actions

For a named connection, choose **Edit** to rotate credentials for the same identity or **Disconnect** to stop using it. Check affected projects first.

In **Channels → Connections**, choose **Delete** from a named GitHub connection’s three-dot menu, or use **Select** to delete several together. You can remove your own personal connections. Only organization admins can remove shared GitHub App connections. If any selected GitHub connection has changed or you lack permission to remove it, the entire GitHub deletion is canceled.

Deletion removes the connection from OpenVibely across all assigned projects. It does not revoke the token or uninstall the App on GitHub. Select a replacement in **Edit Project** for each affected project. A global status card for an older installation has no edit or delete action.

## Status Badges

The card shows one of:

- `Not Configured`
- `Not Connected`
- `Connected`

## How This Relates To Other Pages

- `/channels` configures GitHub integration/auth and GitHub runtime trust/inbox settings.
- Project repository source (`repo_url`/clone behavior) is managed in project settings.
- Task PR creation is done from task `Changes` tab or the generic `github_open_pull_request` runtime tool when available.
- Prompt-driven scheduled GitHub mailbox loops are described in the [GitHub Autonomous SDLC User Guide](./github-autonomous-sdlc-user-guide.md).

## Troubleshooting

- Save fails in PAT mode: token is required.
- Save fails in App mode: App ID, slug, and private key are required.
- For a disconnected App, open **Edit** and check the API endpoint, App ID, installation and private key. An older deployment-wide App awaiting installation can finish setup with **Connect**.

## Personal credentials and fork pull requests

Signed-in users can configure their own GitHub token, Commit author, and Commit email in the GitHub channel settings. Use Look up GitHub identity to fill identity details from GitHub. Personal credentials are kept separate from other users' credentials.

Task Changes controls let you select the local merge method and target branch, or create a pull request to the selected repository and branch. When direct pushes are unavailable, eligible personal-token workflows can publish through a personal fork. Fork pull requests preserve local commit history and link back to the task. The task status displays an open pull request indicator when applicable.

