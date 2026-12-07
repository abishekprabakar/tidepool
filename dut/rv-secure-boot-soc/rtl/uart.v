// 8N1 UART with a single-byte holding register in each direction.
// Register interface is the generated uart_regs module.
`default_nettype none
module uart (
    input  wire        clk,
    input  wire        rst_n,
    input  wire        sel,
    input  wire        we,
    input  wire        re,
    input  wire [11:0] addr,
    input  wire [31:0] wdata,
    input  wire [3:0]  wstrb,
    output wire [31:0] rdata,
    output wire        tx,
    input  wire        rx,
    output wire        irq
);
    wire [7:0]  tx_byte;
    wire        tx_wr, rx_rd;
    wire [15:0] bauddiv;
    wire        irq_en_rx;
    reg         rx_valid;
    reg  [7:0]  rx_byte;
    wire        rx_overrun_set;
    /* verilator lint_off UNUSEDSIGNAL */
    wire        rx_overrun;
    /* verilator lint_on UNUSEDSIGNAL */

    // ---------------- transmitter ----------------
    reg [9:0]  tx_shift;   // {stop, data[7:0], start}
    reg [3:0]  tx_bits;
    reg [15:0] tx_cnt;
    wire       tx_ready = (tx_bits == 4'd0);

    assign tx = (tx_bits == 4'd0) ? 1'b1 : tx_shift[0];

    always @(posedge clk) begin
        if (!rst_n) begin
            tx_shift <= 10'h3FF;
            tx_bits  <= 4'd0;
            tx_cnt   <= 16'd0;
        end else if (tx_bits == 4'd0) begin
            if (tx_wr) begin
                tx_shift <= {1'b1, tx_byte, 1'b0};
                tx_bits  <= 4'd10;
                tx_cnt   <= bauddiv - 16'd1;
            end
        end else if (tx_cnt == 16'd0) begin
            tx_shift <= {1'b1, tx_shift[9:1]};
            tx_bits  <= tx_bits - 4'd1;
            tx_cnt   <= bauddiv - 16'd1;
        end else begin
            tx_cnt <= tx_cnt - 16'd1;
        end
    end

    // ---------------- receiver ----------------
    reg [1:0]  rx_sync;
    reg [3:0]  rx_bits;
    reg [15:0] rx_cnt;
    reg [7:0]  rx_shift;
    reg        rx_busy;
    reg        rx_done;
    wire       rx_in = rx_sync[1];

    always @(posedge clk) begin
        if (!rst_n) begin
            rx_sync  <= 2'b11;
            rx_busy  <= 1'b0;
            rx_bits  <= 4'd0;
            rx_cnt   <= 16'd0;
            rx_shift <= 8'd0;
            rx_done  <= 1'b0;
        end else begin
            rx_sync <= {rx_sync[0], rx};
            rx_done <= 1'b0;
            if (!rx_busy) begin
                if (!rx_in) begin               // start bit edge: sample mid-bit
                    rx_busy <= 1'b1;
                    rx_bits <= 4'd0;
                    rx_cnt  <= {1'b0, bauddiv[15:1]} - 16'd1;
                end
            end else if (rx_cnt == 16'd0) begin
                rx_cnt <= bauddiv - 16'd1;
                if (rx_bits == 4'd0) begin      // middle of start bit
                    if (rx_in) rx_busy <= 1'b0; // glitch, abort
                    rx_bits <= 4'd1;
                end else if (rx_bits <= 4'd8) begin
                    rx_shift <= {rx_in, rx_shift[7:1]};
                    rx_bits  <= rx_bits + 4'd1;
                end else begin                  // stop bit
                    rx_busy <= 1'b0;
                    rx_done <= rx_in;           // only accept a valid stop bit
                end
            end else begin
                rx_cnt <= rx_cnt - 16'd1;
            end
        end
    end

    assign rx_overrun_set = rx_done & rx_valid;
    always @(posedge clk) begin
        if (!rst_n) begin
            rx_valid <= 1'b0;
            rx_byte  <= 8'd0;
        end else begin
            if (rx_done && !rx_valid) begin
                rx_byte  <= rx_shift;
                rx_valid <= 1'b1;
            end
            if (rx_rd) rx_valid <= 1'b0;
        end
    end

    assign irq = irq_en_rx & rx_valid;

    uart_regs u_regs (
        .clk(clk), .rst_n(rst_n),
        .sel(sel), .we(we), .re(re), .addr(addr), .wdata(wdata), .wstrb(wstrb), .rdata(rdata),
        .data_tx_o(tx_byte),
        .data_rx_i(rx_byte),
        .data_wr_o(tx_wr),
        .data_rd_o(rx_rd),
        .status_tx_ready_i(tx_ready),
        .status_rx_valid_i(rx_valid),
        .status_rx_overrun_o(rx_overrun),
        .status_rx_overrun_set_i(rx_overrun_set),
        .bauddiv_div_o(bauddiv),
        .irq_en_rx_o(irq_en_rx)
    );
endmodule
`default_nettype wire
