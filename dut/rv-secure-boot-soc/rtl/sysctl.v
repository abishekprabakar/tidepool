// System control: ID, boot straps, HALT (simulation exit) and a scratch register.
`default_nettype none
module sysctl (
    input  wire        clk,
    input  wire        rst_n,
    input  wire        sel,
    input  wire        we,
    input  wire        re,
    input  wire [11:0] addr,
    input  wire [31:0] wdata,
    input  wire [3:0]  wstrb,
    output wire [31:0] rdata,
    input  wire [1:0]  strap,
    output reg         halt,
    output wire [7:0]  halt_code
);
    wire halt_wr;
    /* verilator lint_off UNUSEDSIGNAL */
    wire [31:0] scratch;
    /* verilator lint_on UNUSEDSIGNAL */

    always @(posedge clk) begin
        if (!rst_n) halt <= 1'b0;
        else if (halt_wr) halt <= 1'b1;
    end

    sysctl_regs u_regs (
        .clk(clk), .rst_n(rst_n),
        .sel(sel), .we(we), .re(re), .addr(addr), .wdata(wdata), .wstrb(wstrb), .rdata(rdata),
        .id_value_i(32'h5B5C0001),
        .strap_sw_sha_i(strap[0]),
        .strap_verbose_i(strap[1]),
        .halt_code_o(halt_code),
        .halt_wr_o(halt_wr),
        .scratch_val_o(scratch)
    );
endmodule
`default_nettype wire
