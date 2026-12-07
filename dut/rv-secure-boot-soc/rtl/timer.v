// 64-bit free-running timer with compare interrupt.
`default_nettype none
module timer (
    input  wire        clk,
    input  wire        rst_n,
    input  wire        sel,
    input  wire        we,
    input  wire        re,
    input  wire [11:0] addr,
    input  wire [31:0] wdata,
    input  wire [3:0]  wstrb,
    output wire [31:0] rdata,
    output wire        irq
);
    reg  [63:0] mtime;
    wire [31:0] cmp_lo, cmp_hi;
    wire        en, ie, match;
    wire [63:0] mtimecmp = {cmp_hi, cmp_lo};

    always @(posedge clk) begin
        if (!rst_n) mtime <= 64'd0;
        else if (en) mtime <= mtime + 64'd1;
    end

    // Edge-detect the compare so MATCH is set once per crossing, not every cycle.
    reg  ge_q;
    wire ge = (mtime >= mtimecmp);
    always @(posedge clk) begin
        if (!rst_n) ge_q <= 1'b0;
        else ge_q <= ge;
    end
    wire match_set = ge & ~ge_q;

    assign irq = ie & match;

    timer_regs u_regs (
        .clk(clk), .rst_n(rst_n),
        .sel(sel), .we(we), .re(re), .addr(addr), .wdata(wdata), .wstrb(wstrb), .rdata(rdata),
        .mtime_lo_val_i(mtime[31:0]),
        .mtime_hi_val_i(mtime[63:32]),
        .mtimecmp_lo_val_o(cmp_lo),
        .mtimecmp_hi_val_o(cmp_hi),
        .ctrl_en_o(en),
        .ctrl_ie_o(ie),
        .status_match_o(match),
        .status_match_set_i(match_set)
    );
endmodule
`default_nettype wire
