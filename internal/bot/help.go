package bot

import "github.com/burhanverse/tgdl/internal/tg"

var helpPages = map[string]string{
	"main": "<b>tgdl</b> — download from almost anywhere and upload to Telegram.\n\n" +
		"Quick start: send <code>/dl &lt;url…&gt;</code> (aliases: <code>/d</code>, <code>/get</code>) with any mix of HTTP/HLS, GoFile, MEGA, Google Drive, magnet/.torrent, or gallery links.\n" +
		"Use /status to watch jobs and the disk governor state, and /cancel to stop them.",
	"dl": "<b>Smart Downloads</b>\n" +
		"• <code>/dl [-e engine] [-m] [-to hosts] [-tg] [-uz] [-p pass] &lt;url…&gt;</code> (aliases: <code>/d</code>, <code>/get</code>) — auto-detects the backend per URL, including mixed batches and replied <code>.txt</code> / <code>.torrent</code> / <code>.metalink</code> files\n" +
		"• <code>-e &lt;direct|aria2|gallery-dl|cyberdrop-dl|umd&gt;</code> — force a specific engine (also supports aria2 flags like <code>-c</code>, <code>-s</code>, <code>--select</code>, <code>--out</code>, <code>--opt k=v</code>)\n" +
		"• <code>/m [-to hosts] [-tg] [-uz]</code> — mirror to enabled hosts (or specific with <code>-to gofile,pd</code>)\n" +
		"• <code>/gofile</code>, <code>/fileditch</code>, <code>/pixeldrain</code> — mirror to a specific host (<code>/gofile</code> downloads if given a GoFile link)\n" +
		"• Legacy presets still work: <code>/direct</code>, <code>/gdl</code>, <code>/cdl</code>, <code>/mega</code>, <code>/gd2tg</code>, <code>/gfdl</code>, <code>/tor</code>, <code>/aria</code>.\n" +
		"• Streaming downloads automatically throttle or pause when disk headroom gets low and resume as uploads drain.\n" +
		"Flags: <code>-m</code> mirror, <code>-to</code> select hosts, <code>-tg</code> also upload to Telegram, <code>-uz</code> extract archives, <code>-p</code> archive password.",
	"tor": "<b>Torrents &amp; aria2</b>\n" +
		"• <code>/dl &lt;magnet | .torrent URL&gt;</code> (or reply to a <code>.torrent</code> / <code>.metalink</code> file) — auto-routes to aria2\n" +
		"• <code>/dl -e aria2 &lt;url&gt; [-c N] [-s N] [--select N] [--cookie 'K=V'] [--out NAME] [--opt k=v]</code>\n" +
		"• Large torrents are pre-flight checked against free disk; use <code>--select</code> to download a subset of files.\n" +
		"• Legacy aliases: <code>/tor</code>, <code>/aria</code>\n" +
		"• <code>/ts [-p provider] [-t type] &lt;query&gt;</code> — search torrent indexers",
	"unzip": "<b>Archives</b>\n" +
		"• <code>/unzip [-p pass]</code> or <code>/dl -uz [-p pass]</code> — reply to an archive or pass URLs; split volumes are detected automatically\n" +
		"Encrypted archives prompt for a password (reply to the prompt).\n" +
		"Multiple archives are extracted into isolated directories and uploaded in archive order, then natural order.",
	"cloud": "<b>Cloud &amp; hosts</b>\n" +
		"• <code>/dl &lt;gdrive_or_mega_or_gofile_link&gt;</code> — auto-routes Google Drive, MEGA, and GoFile links\n" +
		"• <code>/gd2tg</code> (reply with credentials <code>.json</code> to save auth), <code>/mega</code>, <code>/gfdl</code> — legacy cloud commands\n" +
		"• <code>/m</code>, <code>/gofile</code>, <code>/fileditch</code>, <code>/pixeldrain</code> (aliases: <code>/gf</code>, <code>/fd</code>, <code>/pd</code>) — mirror URLs or replied files\n" +
		"• <code>/gofilekey</code>, <code>/pdkey</code>, <code>/fdkey</code> — store your personal API keys",
	"cookies": "<b>Cookies</b>\n" +
		"• <code>/cookies</code> — reply to cookies.txt to save it (used by gallery-dl, cyberdrop-dl and umd)\n" +
		"• <code>/cookies delete</code> — delete saved cookies",
	"rename": "<b>Rename</b>\n" +
		"• Reply to a file with <code>/rename &lt;new name&gt;</code>. The extension is kept automatically.\n" +
		"• Several files: <code>/rename batch</code>, send the files, then send one name per line.",
	"settings": "<b>Owner Settings</b>\n" +
		"Owner-only configuration management inside Telegram:\n" +
		"• <code>/settings</code> — open interactive settings dashboard\n" +
		"• <code>/set &lt;KEY&gt; &lt;value&gt;</code> — change setting live\n" +
		"• <code>/get &lt;KEY&gt;</code> — view setting value and details (with URLs/flags/replies, <code>/get</code> runs a download)\n" +
		"• <code>/unset &lt;KEY&gt;</code> — revert override to default/env\n" +
		"• <code>/settings changed</code> — view all active overrides\n" +
		"• <code>/settings history</code> — view change history and undo\n" +
		"• <code>/settings export</code> — export JSON with secrets redacted\n" +
		"• <code>/settings import</code> — import JSON with diff confirmation\n" +
		"• <code>/restart</code> — cleanly restart bot container",
}

func helpPage(page string) (string, tg.Keyboard) {
	text, ok := helpPages[page]
	if !ok {
		text, page = helpPages["main"], "main"
	}
	b := func(label, data string) tg.Button { return tg.Button{Text: label, Data: "help_page:" + data} }
	kb := tg.Keyboard{
		{b("Downloads", "dl"), b("Torrents", "tor")},
		{b("Archives", "unzip"), b("Cloud", "cloud")},
		{b("Rename", "rename"), b("Cookies", "cookies")},
		{b("Settings", "settings")},
	}
	if page != "main" {
		kb = append(kb, []tg.Button{b("Back", "main")})
	}
	return text, append(kb, []tg.Button{b("Close", "close")})
}
