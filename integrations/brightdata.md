# Bright Data API (Web Unlocker)

Source: https://docs.brightdata.com/scraping-automation/web-unlocker/send-your-first-request
(checked 2026-10-25). Every request is billed to the operator's Bright Data account.

## Authentication

`Authorization: Bearer <API key>`. Dixie adds this header automatically. Never include the key yourself.

## Send a request through a Web Unlocker zone

`POST https://api.brightdata.com/request`

With `call_api`: integration `brightdata`, method `POST`, path `/request`, and a `json_body`.

| field | required | meaning |
|---|---|---|
| `zone` | yes | Name of the operator's Web Unlocker zone (shown on the zone's Overview tab in the Bright Data control panel). Ask the operator if you do not know it. |
| `url` | yes | The target URL to fetch. |
| `format` | yes | `raw` returns the target site's raw response body. |
| `body` | no | Raw POST payload to send to the target URL, as a string, e.g. `"{\"key\":\"value\"}"`. |

Example `json_body`:

```json
{"zone": "web_unlocker1", "url": "https://example.com/", "format": "raw"}
```

The response is the target page's raw content (HTML, JSON, …).

## Notes

- Zones and API keys are created in the Bright Data control panel: zones under Web Access,
  API keys under Account settings → Users → Add API key. A key is shown only once.
- Prefer the free `http_get` tool for ordinary pages. Use Bright Data only when a site blocks direct
  requests or needs geo-specific access, because each call costs money.
- SERP zones are also called through `/request`, with a search-engine results URL as `url`.
  Check Bright Data's SERP API docs for the exact parameters before relying on this.
