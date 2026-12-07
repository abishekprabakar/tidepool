// Memory-mapped SHA-256 accelerator: generated register block + compression core.
`default_nettype none
module sha256_accel (
    input  wire        clk,
    input  wire        rst_n,
    // simple bus (see soc_top.v)
    input  wire        sel,
    input  wire        we,
    input  wire        re,
    input  wire [11:0] addr,
    input  wire [31:0] wdata,
    input  wire [3:0]  wstrb,
    output wire [31:0] rdata,
    output wire        irq
);
    wire         ctrl_start, ctrl_init, ctrl_ie, ctrl_bswap;
    wire         core_busy, core_done;
    wire [255:0] digest;
    wire [511:0] msg;
    wire         done_sticky;
    reg          digest_valid;
    reg  [15:0]  blocks;
    /* verilator lint_off UNUSEDSIGNAL */
    wire [15:0]  msg_wr;
    /* verilator lint_on UNUSEDSIGNAL */

    // START is ignored while the core is busy (documented in the register map).
    wire start = ctrl_start & ~core_busy;

    // The generated register array packs MSG0 into msg[31:0]; the core expects
    // W0 in block[511:480] (FIPS 180-4 word order). Reverse the word order here.
    // (Bug #1 in docs/INTERVIEW_NOTES.md: the first cocotb run hashed the block
    // with W0 and W15 swapped.)
    // The same applies to DIGEST0..7: the core has H0 in digest[255:224].
    wire [511:0] block;
    wire [255:0] digest_regs;
    genvar gi;
    generate
        for (gi = 0; gi < 16; gi = gi + 1) begin : g_swap_msg
            assign block[(15 - gi) * 32 +: 32] = msg[gi * 32 +: 32];
        end
        for (gi = 0; gi < 8; gi = gi + 1) begin : g_swap_digest
            assign digest_regs[gi * 32 +: 32] = digest[(7 - gi) * 32 +: 32];
        end
    endgenerate

    // CTRL.BSWAP: reverse the byte order of MSG writes (little-endian CPU
    // storing a big-endian SHA-256 word). One 32-bit mux on the write path
    // instead of 512 muxes on the block.
    wire        is_msg = (addr[11:6] == 6'b000001);  // 0x40..0x7F
    wire        swap   = ctrl_bswap & is_msg;
    wire [31:0] wdata_in = swap ? {wdata[7:0], wdata[15:8], wdata[23:16], wdata[31:24]} : wdata;
    wire [3:0]  wstrb_in = swap ? {wstrb[0], wstrb[1], wstrb[2], wstrb[3]} : wstrb;

    sha256_regs u_regs (
        .clk(clk), .rst_n(rst_n),
        .sel(sel), .we(we), .re(re), .addr(addr), .wdata(wdata_in), .wstrb(wstrb_in), .rdata(rdata),
        .ctrl_start_o(ctrl_start),
        .ctrl_init_o(ctrl_init),
        .ctrl_ie_o(ctrl_ie),
        .ctrl_bswap_o(ctrl_bswap),
        .status_busy_i(core_busy | start),  // visible in the cycle after the START write
        .status_digest_valid_i(digest_valid),
        .status_blocks_i(blocks),
        .irq_status_done_o(done_sticky),
        .irq_status_done_set_i(core_done),
        .msg_word_o(msg),
        .msg_wr_o(msg_wr),
        .digest_word_i(digest_regs)
    );

    sha256_core u_core (
        .clk(clk), .rst_n(rst_n),
        .start(start), .init(ctrl_init), .block(block),
        .busy(core_busy), .done(core_done), .digest(digest)
    );

    always @(posedge clk) begin
        if (!rst_n) begin
            digest_valid <= 1'b0;
            blocks       <= 16'd0;
        end else begin
            if (start) begin
                digest_valid <= 1'b0;
                if (ctrl_init) blocks <= 16'd0;
            end
            if (core_done) begin
                digest_valid <= 1'b1;
                if (blocks != 16'hFFFF) blocks <= blocks + 16'd1;
            end
        end
    end

    assign irq = ctrl_ie & done_sticky;
endmodule
`default_nettype wire
