import {
  FAQ,
  MCP_URL,
  NEVER_STORED,
  NOT_AFFILIATED,
  OPERATOR_NAME,
  REPO_URL,
  SECURITY_URL,
  SELF_HOSTING_URL,
  SITE_NAME,
  SITE_SUMMARY,
  SITE_URL,
  STORED,
  TOOLS,
  TOOL_GROUPS,
} from './site.ts';

/**
 * Text of /llms.txt (summary) and /llms-full.txt (every fact of the public pages in one file), built from the
 * constants the pages use, so neither can drift from the site or from the tool list the gate compares with
 * internal/tools.
 */

const intro = (): string[] => [
  `# ${SITE_NAME}`,
  '',
  `> ${SITE_SUMMARY} Every call goes to Google directly; contacts are never stored. Open source, written in Go. ${NOT_AFFILIATED}`,
  '',
  `${SITE_NAME} is a hosted remote MCP server for Google Contacts: paste one URL into Claude or ChatGPT, with no stdio, npx or local install. It is free, MIT licensed, and operated by ${OPERATOR_NAME}.`,
  '',
];

const connectSection = (): string[] => [
  '## How to connect',
  '',
  `Connector URL to add in an assistant: ${MCP_URL}`,
  '',
  '1. Claude: Settings, Connectors, Add custom connector. ChatGPT: turn on developer mode, then Create app.',
  '2. Paste the connector URL.',
  '3. Sign in with Google and approve access to your contacts. Access can be revoked at any time from the Google account.',
  '',
];

const toolSection = (): string[] => [
  '## Tools',
  '',
  ...TOOL_GROUPS.flatMap(({ group, title }) => [
    `### ${title}`,
    '',
    ...TOOLS.filter((tool) => tool.group === group).map((tool) => `- \`${tool.name}\`: ${tool.summary}`),
    '',
  ]),
];

const storedSection = (): string[] => [
  '## What the server stores',
  '',
  ...STORED.map((item) => `- ${item}`),
  '',
  '## What the server never stores',
  '',
  ...NEVER_STORED.map((item) => `- ${item}`),
  '',
];

const faqSection = (): string[] => ['## FAQ', '', ...FAQ.flatMap(({ question, answer }) => [`### ${question}`, '', answer, ''])];

const pagesSection = (): string[] => [
  '## Pages',
  '',
  `- [Home](${SITE_URL}/): what the service does and how to connect it.`,
  `- [Privacy policy](${SITE_URL}/privacy): what is stored, what is never stored, and how to erase it.`,
  `- [Terms of service](${SITE_URL}/terms): the conditions for using the hosted service.`,
  `- [Full text for AI assistants](${SITE_URL}/llms-full.txt): every fact above plus the FAQ.`,
  '',
];

const sourceSection = (): string[] => [
  '## Source',
  '',
  `- [Source code and documentation](${REPO_URL}): the Go server and the list of tools.`,
  `- [Self-hosting guide](${SELF_HOSTING_URL}): run your own copy.`,
  `- [Security notes](${SECURITY_URL}): how OAuth, tokens and Google credentials are handled.`,
  '',
];

export const llmsText = (): string =>
  [...intro(), ...connectSection(), ...toolSection(), ...storedSection(), ...pagesSection(), ...sourceSection()].join('\n');

export const llmsFullText = (): string =>
  [...intro(), ...connectSection(), ...toolSection(), ...storedSection(), ...faqSection(), ...pagesSection(), ...sourceSection()].join(
    '\n',
  );
