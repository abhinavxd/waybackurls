# waybackurls

Fetch archived URLs for domains from the Wayback Machine.

## Installation

Download and extract the archive for your platform from [Releases](../../releases).

## Usage

Fetch URLs for a domain, including its subdomains by default.

```sh
./waybackurls example.com
```

Read domains from a file and save URLs, with verbose logs in the terminal.

```sh
cat domains.txt | ./waybackurls -verbose > urls.txt
```

Use `-no-subs` to search only the supplied hostname, excluding www and other subdomains.

```sh
./waybackurls -no-subs example.com
```

Filter captures by date, archived HTTP status, or MIME type.

```sh
./waybackurls -from 2020 -to 2026 -status 200,301 -mime text/html example.com
```

```sh
./waybackurls -from 20200101 -to 20261231 -status 200,301 -mime text/html example.com
```

Export JSONL with the URL, source, capture date, HTTP status, and MIME type.

```sh
./waybackurls -jsonl -limit 100 example.com > captures.jsonl
```

Use `-h` to see all the available options.

Logs go to stderr. Failed runs return a nonzero exit code and may leave incomplete output.

Inspired by [tomnomnom/waybackurls](https://github.com/tomnomnom/waybackurls).
