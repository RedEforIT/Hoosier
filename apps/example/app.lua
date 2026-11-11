local layout = require("layout")

app.get("/", function(req)
    return layout.page("Home", {
        html.h1("Hello from Hoosier"),
        html.p("Built entirely with Lua."),
        html.ul {
            html.li(html.a({ href = "/hello/world" }, "Say hello")),
            html.li(html.a({ href = "/api/status" }, "JSON status")),
        },
    })
end)

-- req.params.name is untrusted. The html builder escapes it automatically,
-- so try /hello/%3Cb%3Ebold%3C%3Eb%3E to see it rendered as text.
app.get("/hello/:name", function(req)
    return layout.page("Hello", {
        html.p("Hello, ", req.params.name, "!"),
        html.p(html.a({ href = "/" }, "Back")),
    })
end)

app.get("/api/status", function(req)
    return json {
        status = "online",
        method = req.method,
    }
end)

app.post("/api/echo", function(req)
    local data = json.decode(req.body)
    if data == nil then
        return json({ error = "invalid JSON" }, 400)
    end
    return json({ you_sent = data })
end)
