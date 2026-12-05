/** Source folder IDs and router-relative paths shared by routes and asset hints. */
export const consoleRoutePaths = {
  'ask-user': '/tools/ask_user',
  'user-requests': '/tools/get_user_requests',
  'web-search': '/tools/web_search',
  'web-fetch': '/tools/web_fetch',
  'extract-key-info': '/tools/extract_key_info',
  'file-io': '/tools/file_io',
  memory: '/tools/memory',
  'call-log': '/tools/call_log',
  settings: '/settings',
  inspector: '/debug',
} as const;
