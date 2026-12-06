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
<link rel="stylesheet" href="/style.css?v=6">
</head>
<body>
<div class="wrap">
  <header class="viewer-head">
    <h1><a href="/" class="wordmark">kami</a> <span class="id">{{.ID}}</span></h1>
    <span class="pill">{{.Size}}</span>
    <span class="pill">{{.Expires}}</span>
    <span class="pill">{{.Hits}} views</span>
  </header>
  <div class="actions">
    <button class="copy" id="copy">Copy text</button>
    <a class="copy" href="{{.RawURL}}">Raw</a>
    <a class="copy" href="{{.RawURL}}?dl=1">Download</a>
  </div>
  <pre class="content" id="body">{{.Content}}</pre>
</div>
<script>
document.getElementById("copy").addEventListener("click", function () {
  var t = document.getElementById("body").textContent;
  var b = this;
  var done = function () { b.textContent = "Copied"; setTimeout(function () { b.textContent = "Copy text"; }, 1400); };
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
<link rel="stylesheet" href="/style.css?v=6">
</head>
<body>
<div class="wrap">
  <header class="site-header">
    <a class="wordmark" href="/">kami</a>
    <p class="intro">{{.Msg}}</p>
  </header>
  <p class="error-code">{{.Code}} · <a href="/">Go home</a></p>
</div>
</body>
</html>
`
