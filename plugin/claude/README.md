# Google Contacts

Search, add, update and organize your Google Contacts from Claude.

This plugin connects Claude to the hosted [google-contacts-mcp](https://github.com/samber/google-contacts-mcp) server. It adds no skills, commands, hooks or local code: the only component is one remote MCP server.

## What you can ask

- "Find the e-mail address of my contact Alex Martin."
- "Add a contact: Jane Doe, jane@example.com, works at Acme."
- "Add this phone number to the contact with e-mail alex@example.com, and keep everything else."
- "List my contact groups and how many contacts each one has."

## Tools

Twelve tools: `search_contacts`, `list_contacts`, `get_contacts`, `create_contacts`, `update_contact`, `upsert_contact_by_email`, `delete_contacts`, `list_contact_groups`, `create_contact_group`, `rename_contact_group`, `delete_contact_group`, `modify_contact_group_members`.

Every tool declares whether it reads or changes your address book. Deleting a contact or a group is flagged as destructive, so Claude asks before it runs.

## Connection and data

- The plugin connects to `https://mcp.google-contacts-mcp.samber.dev/mcp` over HTTPS and nowhere else.
- On first use, Claude opens a Google sign-in. You grant access to Google Contacts only.
- Contacts are read and written live through the Google People API. Contact data is never stored on the server.
- The server keeps an encrypted Google refresh token for your account until you revoke access or stay inactive for 180 days.
- The plugin reads no credential from your machine and runs no local process.

## Requirements

A Google account with Google Contacts.

## Links

- [Website](https://google-contacts-mcp.samber.dev)
- [Privacy policy](https://google-contacts-mcp.samber.dev/privacy)
- [Terms of service](https://google-contacts-mcp.samber.dev/terms)
- [Issues](https://github.com/samber/google-contacts-mcp/issues)
- [Self-hosting](https://github.com/samber/google-contacts-mcp/blob/main/docs/self-hosting.md)

## License

MIT.
