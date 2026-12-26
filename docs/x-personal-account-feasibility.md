# Can I connect a personal X account without a developer app?

A personal X account can authorize a configured developer application. The [official OAuth flow](https://docs.x.com/fundamentals/authentication/oauth-2-0/authorization-code) requires an app registration. OpenVibely supplies no shared credentials or API funding. Signing in to X by itself does not provide the application credentials, endpoint access or billing needed for Developer API streaming.

A separate session-based integration would rely on unofficial interfaces. Operation coverage, reliability, costs and compliance remain unverified. Session credentials can expose the account, and interface changes or enforcement could interrupt access or lead to suspension. Review the [X automation rules](https://help.x.com/en/rules-and-policies/x-automation) before considering that approach. This Developer API integration never accepts session cookies or passwords and cannot fall back to a personal session.
