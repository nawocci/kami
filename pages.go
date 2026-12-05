package main

// viewPage renders a paste for humans. html/template escapes .Content, so a
// paste full of <script> is inert here; /raw is where the bytes come back
// verbatim.
const viewPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.ID}} — kami</title>
<meta name="referrer" content="no-referrer">
<link rel="stylesheet" href="/style.css">
<link rel="icon" href="data:image/svg+xml,<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 32 32'><text y='26' x='2' font-size='26' fill='%23d4563a'>紙</text></svg>">
</head>
<body>
<div class="wrap">
  <div class="viewer-head">
    <h1><a href="/" style="color:inherit">紙</a> <span class="id">{{.ID}}</span></h1>
    <span class="pill">{{.Size}}</span>
    <span class="pill">{{.Expires}}</span>
    <span class="pill">{{.Hits}} views</span>
  </div>
  <div class="actions">
    <button class="copy" id="copy">copy text</button>
    <a class="copy" href="{{.RawURL}}">raw</a>
    <a class="copy" href="{{.RawURL}}?dl=1">download</a>
  </div>
  <pre class="content" id="body">{{.Content}}</pre>
</div>
<script>
document.getElementById("copy").addEventListener("click", function () {
  var t = document.getElementById("body").textContent;
  var b = this;
  var done = function () { b.textContent = "copied"; setTimeout(function () { b.textContent = "copy text"; }, 1400); };
  if (navigator.clipboard) { navigator.clipboard.writeText(t).then(done, done); }
  else {
    var ta = document.createElement("textarea");
    ta.value = t; document.body.appendChild(ta); ta.select();
    try { document.execCommand("copy"); } catch (e) {}
    document.body.removeChild(ta); done();
  }
});
</script>
</body>
</html>
`

const errorPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Code}} — kami</title>
<meta name="referrer" content="no-referrer">
<link rel="stylesheet" href="/style.css">
</head>
<body>
<div class="wrap">
  <header>
    <div class="logo"><span class="kanji">紙</span><span class="latin">kami</span></div>
    <p class="tagline">{{.Msg}}</p>
  </header>
  <p style="text-align:center;color:#8b8b96;font-family:ui-monospace,monospace;font-size:.8rem">
    {{.Code}} &middot; <a href="/">go home</a>
  </p>
</div>
</body>
</html>
`
