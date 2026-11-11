app.get("/", function(req)
    return html.page { title = "t", html.h1("ok") }
end)

app.get("/xss/:v", function(req)
    return html.page { title = "x", html.p(req.params.v) }
end)

app.get("/api/status", function(req)
    return json { status = "online" }
end)

app.post("/echo", function(req)
    local data = json.decode(req.body)
    if data == nil then
        return json({ error = "invalid JSON" }, 400)
    end
    return json({ you_sent = data })
end)

app.post("/form", function(req)
    return json({ name = req.form.name })
end)

app.get("/boom", function(req)
    error("secret internal detail")
end)

app.get("/loop", function(req)
    while true do end
end)

app.get("/nothing", function(req)
end)

app.get("/redirect", function(req)
    return res.redirect("/")
end)

app.get("/headers", function(req)
    return res.header(res.text("x"), "X-Test", "1")
end)

app.get("/newglobal", function(req)
    leaked = true
    return "unreachable"
end)
