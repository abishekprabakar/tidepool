// Byte-writable synchronous RAM.
`default_nettype none
module ram_mem #(
    parameter integer WORDS = 65536
) (
    input  wire                     clk,
    input  wire                     en,
    input  wire [$clog2(WORDS)-1:0] addr,
    input  wire [31:0]              wdata,
    input  wire [3:0]               wstrb,
    output reg  [31:0]              rdata
);
    reg [31:0] mem [0:WORDS-1];
    always @(posedge clk) begin
        if (en) begin
            if (wstrb[0]) mem[addr][7:0]   <= wdata[7:0];
            if (wstrb[1]) mem[addr][15:8]  <= wdata[15:8];
            if (wstrb[2]) mem[addr][23:16] <= wdata[23:16];
            if (wstrb[3]) mem[addr][31:24] <= wdata[31:24];
            rdata <= mem[addr];
        end
    end
endmodule
`default_nettype wire
